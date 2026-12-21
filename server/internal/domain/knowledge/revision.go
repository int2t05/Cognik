// 自动修订先构建候选文件和索引，提交失败不改变在线文章。
package knowledge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// revisionFile 仅认可本文章的独立版本文件，避免清理共享历史路径。
func revisionFile(article *model.KnowledgeArticle) string {
	prefix := strings.TrimSuffix(articleFile(article.KBID, article.ID, true), ".md") + "-"
	key := strings.TrimPrefix(article.MinioPath, minioBucket+"/")
	if strings.HasPrefix(key, prefix) && strings.HasSuffix(key, ".md") {
		id := strings.TrimSuffix(strings.TrimPrefix(key, prefix), ".md")
		if len(id) == 36 && uuid.Validate(id) == nil {
			return key
		}
	}
	return ""
}

// RevisionTransaction 统一使用知识库连接提交正文、工单和索引。
func (r *KnowledgeRepo) RevisionTransaction(ctx context.Context, run func(*gorm.DB) error) error {
	return r.db.WithContext(ctx).Transaction(run)
}

// RevisionEntry 仅暴露历史正文和存档时间，不返回回源信息。
type RevisionEntry struct {
	Version   int64     `json:"version"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

// RevisionHistory 使用版本游标，避免新增快照导致翻页重复。
func (s *KnowledgeService) RevisionHistory(ctx context.Context, id, before int64) (int64, []RevisionEntry, bool, error) {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return 0, nil, false, err
	}
	entries := make([]RevisionEntry, 0)
	var paused int64
	err = s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		if err := pausedSource(tx, id, article.ProcessingVersion).Count(&paused).Error; err != nil {
			return err
		}
		q := tx.Model(&model.ArticleRevision{}).Select("version,content,created_at").Where("article_id=?", id)
		if before > 0 {
			q = q.Where("version < ?", before)
		}
		return q.Order("version DESC").Limit(11).Find(&entries).Error
	})
	return article.ProcessingVersion, entries, paused == 1, err
}

// 仅处理人工恢复产生的暂停，不将普通文章或旧版工单加入自动调研。
func pausedSource(tx *gorm.DB, id, version int64) *gorm.DB {
	return tx.Model(&model.Ticket{}).Where("related_article_id=? AND turbo_article_version=? AND source=? AND status=? AND turbo_review='indexed' AND turbo_source_state='restored' AND turbo_ready_at IS NULL", id, version, model.TicketSourceTurbo, model.TicketStatusResolved)
}

// ResumeSourceChecks 只恢复单篇排期，实际联网仍由后台执行时的全局开关决定。
func (s *KnowledgeService) ResumeSourceChecks(ctx context.Context, id, expected, actor int64) error {
	return s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		conflict := errcode.AppError{Code: errcode.ErrConflict, Message: "文章版本或复查状态已变化，请刷新后重试"}
		var ticket model.Ticket
		result := pausedSource(tx, id, expected).Clauses(clause.Locking{Strength: "UPDATE"}).Limit(1).Find(&ticket)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 || ticket.RelatedKBID == nil {
			return conflict
		}
		var article model.KnowledgeArticle
		result = tx.Where("kb_id IN (?)", NewKnowledgeRepo(tx).visibleBases(ctx).Select("id")).Select("id").Clauses(clause.Locking{Strength: "SHARE"}).
			Where("id=? AND kb_id=? AND processing_version=? AND status=? AND process_status='completed'", id, *ticket.RelatedKBID, expected, model.ArticleStatusPublished).Limit(1).Find(&article)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return conflict
		}
		if err := tx.Model(&ticket).Updates(map[string]any{"turbo_ready_at": gorm.Expr("now()"), "turbo_source_state": ""}).Error; err != nil {
			return err
		}
		if err := tx.Create(&model.TicketRecord{TicketID: ticket.ID, OperatorID: actor, Action: "source_checks_resumed", Content: "已恢复文章自动复查，等待 Turbo 调度"}).Error; err != nil {
			return err
		}
		if s.auditWriter == nil {
			return errors.New("未配置来源复查审计")
		}
		return s.auditWriter.WriteWithTx(ctx, tx, actor, "knowledge.resume_checks", "knowledge_article", id, fmt.Sprintf(`{"version":%d}`, expected))
	})
}

// RestoreRevision 恢复正文时创建新版本，保留恢复前快照并暂停该工单的自动更新。
func (s *KnowledgeService) RestoreRevision(ctx context.Context, id, version, expected, actor int64) error {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return err
	}
	conflict := errcode.AppError{Code: errcode.ErrConflict, Message: "文章状态或版本已变化，请刷新后重试"}
	if article.Status != model.ArticleStatusPublished || article.ProcessStatus != "completed" || article.ProcessingVersion != expected || version >= expected {
		return conflict
	}
	var snapshot model.ArticleRevision
	err = s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		return tx.Where("article_id=? AND version=?", id, version).Take(&snapshot).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errcode.AppError{Code: errcode.ErrNotFound, Message: "文章版本不存在"}
	}
	if err != nil {
		return err
	}
	err = s.PublishRevision(ctx, article, snapshot.Content, func(tx *gorm.DB) error {
		var ticket model.Ticket
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("related_article_id=? AND related_kb_id=? AND source=? AND turbo_review='indexed' AND turbo_article_version=?", id, article.KBID, model.TicketSourceTurbo, expected).Take(&ticket).Error; err != nil {
			return err
		}
		if err := tx.Create(&model.ArticleRevision{ArticleID: id, Version: expected, Content: article.Content, Evidence: ticket.TurboEvidence}).Error; err != nil {
			return err
		}
		if err := tx.Model(&ticket).Updates(map[string]any{
			"turbo_claim": "", "turbo_revision": nil, "turbo_revision_at": nil, "turbo_revision_result": "", "turbo_ready_at": nil,
			"turbo_evidence": snapshot.Evidence, "turbo_source_checks": nil, "turbo_source_checked_at": nil, "turbo_source_state": "restored", "turbo_article_version": expected + 1,
		}).Error; err != nil {
			return err
		}
		detail := fmt.Sprintf("恢复文章版本 %d，暂停此文章的自动更新", version)
		if err := tx.Create(&model.TicketRecord{TicketID: ticket.ID, OperatorID: actor, Action: "revision_restored", Content: detail}).Error; err != nil {
			return err
		}
		if s.auditWriter == nil {
			return errors.New("未配置版本恢复审计")
		}
		versions := fmt.Sprintf(`{"from":%d,"restored":%d,"current":%d}`, expected, version, expected+1)
		return s.auditWriter.WriteWithTx(ctx, tx, actor, "knowledge.restore", "knowledge_article", id, versions)
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return conflict
	}
	return err
}

// PublishRevision 用工单锁保护版本切换，外部服务调用全部在事务前完成。
func (s *KnowledgeService) PublishRevision(ctx context.Context, article *model.KnowledgeArticle, content string, guard func(*gorm.DB) error) error {
	if s.processor == nil || s.store == nil || strings.TrimSpace(content) == "" {
		return errors.New("修订正文或索引服务不可用")
	}
	if err := s.validateKBEmbeddingConfig(&article.KnowledgeBase); err != nil {
		return err
	}
	meta := ArticleMeta{Type: article.ArticleType, Tags: unmarshalTags(article.Tags), SourceType: "deep_research", Created: article.CreatedAt.Format(time.RFC3339)}
	formatted := RenderArticleFile(meta, article.Title, content)
	words, chunks, err := s.processor.PrepareRevision(ctx, article.ID, article.KBID, formatted, s.effectiveEmbeddingModel(article.KnowledgeBase.EmbeddingModel), s.AllowsEmbedding)
	if err != nil {
		return fmt.Errorf("准备修订向量: %w", err)
	}
	canonical := articleFile(article.KBID, article.ID, true)
	key := strings.TrimSuffix(canonical, ".md") + "-" + uuid.NewString() + ".md"
	previous := revisionFile(article)
	if s.storage != nil {
		if err := s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
			return registerRevisionFile(tx, article, key)
		}); err != nil {
			return err
		}
	}
	if err := s.uploadArticleFileSync(ctx, minioBucket, key, formatted, nil); err != nil {
		return err
	}
	err = s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		if s.storage != nil {
			res := tx.Where("path=? AND article_id=? AND kb_id=?", key, article.ID, article.KBID).Delete(&model.RevisionFileCleanup{})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return errors.New("修订文件登记已过期")
			}
			if previous != "" {
				if err := registerRevisionFile(tx, article, previous); err != nil {
					return err
				}
			}
		}
		if err := guard(tx); err != nil {
			return err
		}
		var current model.KnowledgeArticle
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND kb_id=? AND status=? AND process_status='completed' AND processing_version=? AND updated_at=?", article.ID, article.KBID, model.ArticleStatusPublished, article.ProcessingVersion, article.UpdatedAt).Take(&current).Error; err != nil {
			return err
		}
		if err := s.store.ReplaceVectorsWithTx(ctx, tx, article.ID, chunks); err != nil {
			return err
		}
		return tx.Model(&current).Updates(map[string]any{
			"content": content, "minio_path": minioBucket + "/" + key, "processing_version": article.ProcessingVersion + 1,
			"chunk_count": len(chunks), "word_count": words,
		}).Error
	})
	old := strings.TrimPrefix(article.MinioPath, minioBucket+"/")
	if err != nil {
		// 提交成功时登记已移除，提交响应丢失也不会删除在线文件。
		s.finishRevisionFile(key)
		return err
	}
	if s.onKBChanged != nil {
		s.onKBChanged(article.KBID)
	}
	if previous != "" {
		s.finishRevisionFile(previous)
	} else if old == canonical || old == articleFile(article.KBID, article.ID, false) {
		s.cleanupSupersededArticleFile(article.ID, old, key)
	}
	return nil
}
