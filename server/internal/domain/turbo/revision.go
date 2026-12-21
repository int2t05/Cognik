// 从持久化候选恢复自动发布，独立于门户问答和原始工单消费。
package turbo

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"cognik/internal/domain/knowledge"
	"cognik/internal/shared/model"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (c *Curator) RunRevisions(ctx context.Context) {
	runPeriodic(ctx, "Turbo 修订发布", nil, c.PublishOneRevision)
}

// PublishOneRevision 使用独立到期时间。崩溃后租约到期可恢复，已到来源复查时间则先重新取证。
func (c *Curator) PublishOneRevision(ctx context.Context) error {
	var item model.Ticket
	err := c.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		enabled, err := c.mode.LockEnabled(tx)
		if err != nil || !enabled {
			return err
		}
		res := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED", Table: clause.Table{Name: "tickets"}}).
			Joins("JOIN knowledge_articles a ON a.id=tickets.related_article_id AND a.kb_id=tickets.related_kb_id AND a.processing_version=tickets.turbo_article_version").
			Where("tickets.related_kb_id IN (SELECT id FROM knowledge_bases WHERE owner_id IS NULL AND organization_id IS NULL)").
			Where("tickets.source=? AND tickets.status=? AND tickets.turbo_review='indexed' AND tickets.turbo_source_state IN ('changed','gone') AND tickets.turbo_revision_at<=now() AND tickets.turbo_ready_at>now() AND tickets.turbo_revision IS NOT NULL", model.TicketSourceTurbo, model.TicketStatusResolved).
			Where("a.status=? AND a.process_status='completed'", model.ArticleStatusPublished).
			Order("tickets.turbo_revision_at,tickets.id").Limit(1).Find(&item)
		if res.Error != nil || res.RowsAffected == 0 {
			return res.Error
		}
		if localResearchOnly(item) {
			return pauseLocalResearch(ctx, tx, c.tickets, &item)
		}
		// 过期租约也计入尝试次数，避免处理器崩溃时无限重建同一版本。
		if item.TurboReviewAttempts >= maxReviewAttempts {
			if err := tx.Model(&item).UpdateColumns(map[string]any{"turbo_claim": "", "turbo_revision_at": nil}).Error; err != nil {
				return err
			}
			return c.tickets.RecordTurboAction(ctx, tx, item.ID, "turbo_revision_deferred", "revision_deferred", "修订发布多次未完成，保留原版本，等待下次来源复查")
		}
		item.TurboClaim = uuid.NewString()
		return tx.Model(&item).UpdateColumns(map[string]any{"turbo_claim": item.TurboClaim, "turbo_review_attempts": item.TurboReviewAttempts + 1, "turbo_revision_at": gorm.Expr("now() + interval '6 minutes'")}).Error
	})
	if err != nil || item.ID == 0 || item.TurboClaim == "" {
		return err
	}
	work, stop := watchIndexedClaim(ctx, c.db, c.mode, item, true)
	defer stop()
	taskCtx, cancel := context.WithTimeout(work, 5*time.Minute)
	defer cancel()
	var candidate sourceRevision
	if json.Unmarshal(item.TurboRevision, &candidate) != nil || candidate.ArticleID != *item.RelatedArticleID || candidate.ArticleVersion != item.TurboArticleVersion {
		return errors.New("修订候选版本无效")
	}
	body, refs, ok := strings.Cut(candidate.Content, referenceHeading)
	expected, err := referenceBlock(body, candidate.Sources)
	if !ok || err != nil || strings.TrimSpace(refs) != expected {
		return errors.New("候选引用清单无效")
	}
	article, err := knowledge.NewKnowledgeRepo(c.db).FindArticleByID(taskCtx, candidate.ArticleID)
	if err != nil {
		return err
	}
	if article.ProcessingVersion != candidate.ArticleVersion || article.KBID != *item.RelatedKBID {
		return errCurationLease
	}
	evidence, err := json.Marshal(candidate.Sources)
	if err != nil {
		return err
	}
	err = c.kb.PublishRevision(taskCtx, article, candidate.Content, func(tx *gorm.DB) error {
		enabled, err := c.mode.LockEnabled(tx)
		if err != nil {
			return err
		}
		if !enabled {
			return errCurationLease
		}
		res := tx.Model(&model.Ticket{}).Where("id=? AND status=? AND turbo_claim=? AND turbo_revision_at>now() AND turbo_ready_at>now() AND related_article_id=? AND turbo_article_version=? AND turbo_revision=?",
			item.ID, model.TicketStatusResolved, item.TurboClaim, article.ID, article.ProcessingVersion, item.TurboRevision).
			Updates(map[string]any{
				"turbo_revision": nil, "turbo_revision_result": "", "turbo_revision_at": nil, "turbo_claim": "",
				"turbo_review_attempts": 0,
				"turbo_article_version": article.ProcessingVersion + 1, "turbo_evidence": datatypes.JSON(evidence),
				"turbo_source_state": "", "turbo_source_checks": nil,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errCurationLease
		}
		old := model.ArticleRevision{ArticleID: article.ID, Version: article.ProcessingVersion, Content: article.Content, Evidence: item.TurboEvidence}
		if err := tx.Create(&old).Error; err != nil {
			return err
		}
		return c.tickets.RecordTurboAction(taskCtx, tx, item.ID, "turbo_revision_published", "revision_published", "修订正文、来源与索引已同步切换")
	})
	if errors.Is(err, context.Canceled) && work.Err() != nil {
		if errors.Is(context.Cause(work), errClaimLost) {
			return nil
		}
		return context.Cause(work)
	}
	return err
}
