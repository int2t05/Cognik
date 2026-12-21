// 本地图片只做只读盘点。文件与数据库跨介质，单次未命中不能证明文件可删除。
package knowledge

import (
	"context"
	"log/slog"
	"os"
	"regexp"
	"time"
)

var parsedImageName = regexp.MustCompile(`^[0-9a-f]{16}\.[a-zA-Z0-9]+$`)

// CountUnreferencedImages 仅统计解析器生成的候选文件，不输出路径和私库正文。
func (r *KnowledgeRepo) CountUnreferencedImages(ctx context.Context, dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	candidates := make(map[string]struct{})
	for _, entry := range entries {
		if entry.Type().IsRegular() && parsedImageName.MatchString(entry.Name()) {
			candidates[entry.Name()] = struct{}{}
		}
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	// 维护任务覆盖所有库、所有状态和可恢复历史，不走用户列表分页。
	rows, err := r.db.WithContext(ctx).Raw(`
 SELECT (regexp_matches(content, 'images?/([0-9a-f]{16}[.][a-zA-Z0-9]+)', 'g'))[1]
 FROM (
 SELECT content FROM knowledge_articles WHERE content LIKE '%image%'
 UNION ALL SELECT content FROM article_revisions WHERE content LIKE '%image%'
 ) AS bodies`).Rows()
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return 0, err
		}
		delete(candidates, name)
		if len(candidates) == 0 {
			return 0, nil
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return len(candidates), nil
}

func (r *KnowledgeRepo) RunImageAudit(ctx context.Context, dir string) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			scan, cancel := context.WithTimeout(ctx, time.Minute)
			n, err := r.CountUnreferencedImages(scan, dir)
			cancel()
			if err != nil {
				slog.Warn("图片引用检查失败", "error", err)
			} else if n > 0 {
				slog.Info("图片引用待核查", "count", n)
			}
		}
	}
}
