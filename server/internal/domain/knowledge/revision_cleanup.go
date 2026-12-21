// 修订文件使用唯一键。发布和回收互斥消费同一条登记，防止超时任务引用已删除文件。
package knowledge

import (
	"context"
	"log/slog"
	"time"

	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/pathutil"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func registerRevisionFile(tx *gorm.DB, article *model.KnowledgeArticle, key string) error {
	return tx.Model(&model.RevisionFileCleanup{}).Create(map[string]any{
		"path": key, "article_id": article.ID, "kb_id": article.KBID,
		"ready_at": gorm.Expr("now() + interval '1 hour'"),
	}).Error
}

// RunRevisionFileCleanup 启动时立即检查，之后每分钟处理一批。失败的文件留待重试。
func (s *KnowledgeService) RunRevisionFileCleanup(ctx context.Context) {
	if s.storage == nil {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		for i := 0; i < 32 && ctx.Err() == nil; i++ {
			found, err := s.CleanupOneRevisionFile(ctx)
			if err != nil {
				slog.Warn("修订文件回收失败", "error", err)
				break
			}
			if !found {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *KnowledgeService) CleanupOneRevisionFile(ctx context.Context) (bool, error) {
	return s.cleanupRevisionFile(ctx, "")
}

func (s *KnowledgeService) cleanupRevisionFile(ctx context.Context, key string) (bool, error) {
	if s.storage == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var job model.RevisionFileCleanup
	var removeErr error
	err := s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		query := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		if key == "" {
			query = query.Where("ready_at <= now()").Order("ready_at, path")
		} else {
			query = query.Where("path=?", key)
		}
		res := query.Limit(1).Find(&job)
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		article := model.KnowledgeArticle{ID: job.ArticleID, KBID: job.KBID, MinioPath: minioBucket + "/" + job.Path}
		if job.Path != "" && job.ArticleID > 0 && job.KBID > 0 && revisionFile(&article) == job.Path {
			var refs int64
			if err := tx.Model(&model.KnowledgeArticle{}).Where("minio_path=?", article.MinioPath).Count(&refs).Error; err != nil {
				return err
			}
			if refs == 0 {
				dir, name := pathutil.SplitFileKey(job.Path)
				deleteCtx, stop := context.WithTimeout(ctx, 5*time.Second)
				removeErr = s.storage.DeleteFile(deleteCtx, minioBucket, dir, name)
				stop()
				if removeErr != nil {
					return tx.Model(&job).Update("ready_at", gorm.Expr("now()+interval '10 minutes'")).Error
				}
			}
		}
		return tx.Delete(&job).Error
	})
	if err != nil {
		return false, err
	}
	return job.Path != "", removeErr
}

func (s *KnowledgeService) finishRevisionFile(key string) {
	if _, err := s.cleanupRevisionFile(context.Background(), key); err != nil {
		slog.Warn("修订文件暂未回收", "error", err)
	}
}
