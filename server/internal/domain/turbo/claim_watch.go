package turbo

import (
	"context"
	"errors"
	"time"

	systemconfig "cognik/internal/domain/system/config"
	"cognik/internal/shared/model"
	"gorm.io/gorm"
)

var errClaimLost = errors.New("Turbo 任务已停用或被接管")

func watchProcessingClaim(parent context.Context, db *gorm.DB, mode *systemconfig.TurboMode, item model.Ticket) (context.Context, func() error) {
	return watchClaim(parent, db, mode, "SELECT EXISTS (SELECT 1 FROM tickets WHERE id=? AND status=? AND turbo_claim=? AND turbo_ready_at>now())", item.ID, model.TicketStatusProcessing, item.TurboClaim)
}

func watchGapClaim(ctx context.Context, db *gorm.DB, mode *systemconfig.TurboMode, gap model.TurboGap) (context.Context, func() error) {
	return watchClaim(ctx, db, mode, "SELECT EXISTS (SELECT 1 FROM turbo_gaps WHERE id=? AND status=? AND claim=? AND ready_at>now())", gap.ID, statusRunning, gap.Claim)
}

func watchIndexedClaim(ctx context.Context, db *gorm.DB, mode *systemconfig.TurboMode, item model.Ticket, publishing bool) (context.Context, func() error) {
	lease := "t.turbo_revision_at IS NULL"
	if publishing {
		lease = "t.turbo_revision_at>now()"
	}
	return watchClaim(ctx, db, mode, `SELECT EXISTS (SELECT 1 FROM tickets t
 JOIN knowledge_articles a ON a.id=t.related_article_id AND a.kb_id=t.related_kb_id
 WHERE t.id=? AND t.status=? AND t.turbo_claim=? AND t.turbo_review='indexed'
 AND t.turbo_ready_at>now() AND t.turbo_article_version=? AND a.processing_version=t.turbo_article_version
 AND a.status=? AND a.process_status='completed' AND `+lease+")",
		item.ID, model.TicketStatusResolved, item.TurboClaim, item.TurboArticleVersion, model.ArticleStatusPublished)
}

// watchClaim 在外部调用期间检查共享状态，停止后等待检查退出。
// 短任务不增加查询。提交时仍由原事务锁最终确认资格。
func watchClaim(parent context.Context, db *gorm.DB, mode *systemconfig.TurboMode, query string, args ...any) (context.Context, func() error) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			probe, stop := context.WithTimeout(ctx, time.Second)
			enabled, err := mode.Enabled(probe)
			var active bool
			if err == nil && enabled {
				err = db.WithContext(probe).Raw(query, args...).Scan(&active).Error
			}
			stop()
			if err != nil {
				cancel(err)
				return
			}
			if !active {
				cancel(errClaimLost)
				return
			}
		}
	}()
	return ctx, func() error {
		cancel(nil)
		<-done
		if parent.Err() != nil {
			return parent.Err()
		}
		if cause := context.Cause(ctx); cause != context.Canceled {
			return cause
		}
		return nil
	}
}
