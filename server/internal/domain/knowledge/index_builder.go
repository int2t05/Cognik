// Package knowledge 知识库领域业务逻辑、数据访问与 HTTP 处理。
//
// index_builder.go：INDEX.md 页目录自动重建——从已发布文章的 frontmatter 元数据
// 按 type 分组、按 title 排序渲染。文件即真相：INDEX.md 是派生索引，可从文章重建。
package knowledge

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/pathutil"
)

// 索引重建并发控制：per-kbID 互斥 + dirty-flag 循环。
// 并发发布多篇 → 仅首个重建跑，其余标 dirty → 首个重建完后检测 dirty 再跑一次拾取全部变更。
// 避免共享 .tmp 路径写交错损坏 INDEX.md。
var (
	idxMu       sync.Mutex
	idxBuilding = map[int64]bool{} // kbID → 正在重建
	idxDirty    = map[int64]bool{} // kbID → 重建期间有新变更，需再跑一次
)

// RebuildKBIndex 包级函数——直接用 repo 查询已发布文章，重建 INDEX.md。
// 用于 onKBChanged 回调（避免循环引用 KnowledgeService）。
// 并发安全：per-kbID 锁 + dirty-flag 循环——首个重建期间到达的请求标 dirty，首个完成后再跑一次拾取全部变更。
func RebuildKBIndex(repo knowledgeRepo, kbID int64, outputDir string) {
	// 抢占重建权：已有人在重建则标 dirty 让其重跑，自己直接返回
	idxMu.Lock()
	if idxBuilding[kbID] {
		idxDirty[kbID] = true
		idxMu.Unlock()
		return
	}
	idxBuilding[kbID] = true
	// 正常退出时仍持锁，异常退出时重新加锁，避免清掉下一轮的重建权。
	locked := true
	defer func() {
		if !locked {
			idxMu.Lock()
		}
		delete(idxBuilding, kbID)
		delete(idxDirty, kbID)
		idxMu.Unlock()
	}()

	for {
		locked = false
		idxMu.Unlock()
		rebuildIndexOnce(repo, kbID, outputDir)
		// 检查是否重建期间有新变更，有则再跑一次（拾取所有并发发布的文章）
		idxMu.Lock()
		locked = true
		if !idxDirty[kbID] {
			return
		}
		idxDirty[kbID] = false
	}
}

// rebuildIndexOnce 执行一次 INDEX.md 重建（DB 查询 → render → 原子写）。
func rebuildIndexOnce(repo knowledgeRepo, kbID int64, outputDir string) {
	ctx := context.Background()
	if _, err := repo.FindKBByID(ctx, kbID); err != nil {
		return
	}
	articles, _, err := repo.ListArticles(ctx, kbID, int(model.ArticleStatusPublished), 0, "", "", 1, 10000)
	if err != nil {
		slog.Warn("INDEX.md 重建：查询文章失败", "kb_id", kbID, "error", err)
		return
	}

	groups := make(map[string][]indexEntry)
	for _, a := range articles {
		dir, filename := pathutil.SplitFileKey(strings.TrimPrefix(a.MinioPath, minioBucket+"/"))
		if dir != articleFileDir(kbID, true) || filename == "" {
			continue
		}
		var tagList []string
		if len(a.Tags) > 0 {
			_ = json.Unmarshal(a.Tags, &tagList)
		}
		entryType := a.ArticleType
		if entryType == "" {
			entryType = "guide"
		}
		groups[entryType] = append(groups[entryType], indexEntry{
			title: a.Title,
			tags:  tagList,
			file:  filename,
		})
	}

	content := renderIndexMarkdown(groups)
	outputPath := filepath.Join(outputDir, "INDEX.md")
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		slog.Warn("INDEX.md 重建：创建目录失败", "kb_id", kbID, "error", err)
		return
	}
	// 唯一 tmp 路径防并发写交错（防御性，锁已保证单重建）
	tmpPath := fmt.Sprintf("%s.%d.tmp", outputPath, time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, []byte(content), 0644); err != nil {
		slog.Warn("INDEX.md 重建：写入失败", "kb_id", kbID, "error", err)
		return
	}
	if err := os.Rename(tmpPath, outputPath); err != nil {
		slog.Warn("INDEX.md 重建：重命名失败", "kb_id", kbID, "error", err)
		return
	}
	slog.Info("INDEX.md 重建完成", "kb_id", kbID, "articles", len(articles))
}

// indexEntry INDEX.md 条目。
type indexEntry struct {
	title string
	tags  []string
	file  string
}

// renderIndexMarkdown 渲染 INDEX.md 内容：按 type 分组，组内按 title 排序。
func renderIndexMarkdown(groups map[string][]indexEntry) string {
	var sb strings.Builder
	sb.WriteString("<!-- 自动生成，禁止手编 -->\n")
	sb.WriteString("# 知识库目录\n\n")

	// 按 type 名称排序（字母序）
	typeNames := make([]string, 0, len(groups))
	for name := range groups {
		typeNames = append(typeNames, name)
	}
	sort.Strings(typeNames)

	for _, typeName := range typeNames {
		entries, ok := groups[typeName]
		if !ok || len(entries) == 0 {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].title < entries[j].title })
		sb.WriteString(fmt.Sprintf("## %s\n", typeName))
		for _, e := range entries {
			tagsStr := ""
			if len(e.tags) > 0 {
				tagsStr = " `" + strings.Join(e.tags, "` `") + "`"
			}
			sb.WriteString(fmt.Sprintf("- [%s](published/%s)%s\n", e.title, e.file, tagsStr))
		}
		sb.WriteString("\n")
	}
	return strings.TrimSpace(sb.String()) + "\n"
}
