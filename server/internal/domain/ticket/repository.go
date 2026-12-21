// Package ticket 工单领域数据访问、业务逻辑与 HTTP Handler。
//
// repository.go 封装 tickets / ticket_records 表 CRUD。
package ticket

import (
	"context"
	"time"

	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/dbutil"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// TicketRepo 工单数据访问
type TicketRepo struct {
	db *gorm.DB
}

// NewTicketRepo 创建 TicketRepo 实例
func NewTicketRepo(db *gorm.DB) *TicketRepo {
	return &TicketRepo{db: db}
}

// =============================================================================
// Ticket
// =============================================================================

// Create 创建工单工单。
func (r *TicketRepo) Create(ctx context.Context, ticket *model.Ticket) error {
	return r.db.WithContext(ctx).Create(ticket).Error
}

// FindByID 按 ID 查询工单，预加载 User 和 TicketRecords。
func (r *TicketRepo) FindByID(ctx context.Context, id int64) (*model.Ticket, error) {
	var ticket model.Ticket
	err := r.db.WithContext(ctx).Preload("User").
		Preload("TicketRecords", func(db *gorm.DB) *gorm.DB {
			return db.Order("created_at ASC")
		}).
		Where("id = ?", id).
		First(&ticket).Error
	if err != nil {
		return nil, err
	}
	return &ticket, nil
}

// BatchDelete 批量删除工单（含关联处理记录）。
func (r *TicketRepo) BatchDelete(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if err := r.db.WithContext(ctx).Where("ticket_id IN ?", ids).Delete(&model.TicketRecord{}).Error; err != nil {
		return 0, err
	}
	res := r.db.WithContext(ctx).Delete(&model.Ticket{}, ids)
	return res.RowsAffected, res.Error
}

// Update 核对编辑时读取的状态，防止调研刚关联草稿或另一人改题后仍按旧快照提交。
func (r *TicketRepo) Update(ctx context.Context, before *model.Ticket, fields map[string]any) (int64, error) {
	query := r.db.WithContext(ctx).Model(&model.Ticket{}).
		Where("id = ? AND user_id = ? AND status = ?", before.ID, before.UserID, before.Status)
	if before.Source == model.TicketSourceTurbo {
		query = query.Where("title = ? AND description = ? AND related_article_id IS NOT DISTINCT FROM ? AND turbo_claim = ? AND turbo_review = ?",
			before.Title, before.Description, before.RelatedArticleID, before.TurboClaim, before.TurboReview)
	}
	res := query.Updates(fields)
	return res.RowsAffected, res.Error
}

// UpdateStatus 人工变更状态时同步作废代理租约，补充后仍由人工处理。
func (r *TicketRepo) UpdateStatus(ctx context.Context, before *model.Ticket, newStatus int16) (int64, error) {
	fields := map[string]any{"status": newStatus}
	if before.Source == model.TicketSourceTurbo {
		fields["turbo_claim"] = ""
		fields["turbo_ready_at"] = nil
		if newStatus == model.TicketStatusNeedSupplement || newStatus == model.TicketStatusProcessing {
			fields["turbo_review"] = "needs_attention"
		}
	}
	return r.Update(ctx, before, fields)
}

// IncrementSupplementCount 原子自增补充信息计数（WHERE supplement_count < 3，SQL 级 CAS）。
func (r *TicketRepo) IncrementSupplementCount(ctx context.Context, id int64) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.Ticket{}).Where("id = ? AND supplement_count < 3", id).
		UpdateColumn("supplement_count", gorm.Expr("supplement_count + 1"))
	return result.RowsAffected > 0, result.Error
}

// ListByUser 分页查询指定用户的工单列表。
func (r *TicketRepo) ListByUser(ctx context.Context, userID int64, page, pageSize int, keyword string, status int) ([]model.Ticket, int64, error) {
	var tickets []model.Ticket
	var total int64

	query := r.db.WithContext(ctx).Model(&model.Ticket{}).Where("user_id = ?", userID)
	if status >= 0 {
		query = query.Where("status = ?", status)
	}
	if keyword != "" {
		like := "%" + dbutil.EscapeLike(keyword) + "%"
		query = query.Where("(title ILIKE ? ESCAPE '\\' OR ticket_no ILIKE ? ESCAPE '\\' OR description ILIKE ? ESCAPE '\\')", like, like, like)
	}

	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	if err := query.Offset(offset).Limit(pageSize).Order("id DESC").Find(&tickets).Error; err != nil {
		return nil, 0, err
	}

	return tickets, total, nil
}

// ListAll 分页查询全部工单，支持按状态筛选。
func (r *TicketRepo) ListAll(ctx context.Context, status int, page, pageSize int, keyword string) ([]model.Ticket, int64, error) {
	var tickets []model.Ticket
	var total int64

	query := r.db.WithContext(ctx).Model(&model.Ticket{})
	if status >= 0 {
		query = query.Where("status = ?", status)
	}
	if keyword != "" {
		like := "%" + dbutil.EscapeLike(keyword) + "%"
		query = query.Where("(title ILIKE ? ESCAPE '\\' OR ticket_no ILIKE ? ESCAPE '\\' OR description ILIKE ? ESCAPE '\\')", like, like, like)
	}

	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	if err := query.Offset(offset).Limit(pageSize).Order("id DESC").Find(&tickets).Error; err != nil {
		return nil, 0, err
	}

	// 批量查询用户名并填充
	if len(tickets) > 0 {
		ids := make([]int64, len(tickets))
		for i, t := range tickets {
			ids[i] = t.UserID
		}
		var users []model.User
		if err := r.db.WithContext(ctx).Where("id IN ?", ids).Find(&users).Error; err != nil {
			return nil, 0, err
		}
		userMap := make(map[int64]model.User, len(users))
		for _, u := range users {
			userMap[u.ID] = u
		}
		for i := range tickets {
			if u, ok := userMap[tickets[i].UserID]; ok {
				tickets[i].User = u
			}
		}
	}

	return tickets, total, nil
}

// activeTicketStatuses 是仍可关闭或发送超时提醒的工单状态。
var activeTicketStatuses = []int16{model.TicketStatusPending, model.TicketStatusProcessing, model.TicketStatusNeedSupplement}

// AutoCloseTickets 原子关闭超期工单并返回被关闭的 ticket ID 列表。
func (r *TicketRepo) AutoCloseTickets(ctx context.Context, olderThan time.Time) ([]int64, error) {
	var ids []int64
	err := r.db.WithContext(ctx).Raw(
		`UPDATE tickets SET status = ?, updated_at = NOW()
		 WHERE status IN ? AND created_at < ?
		 RETURNING id`,
		model.TicketStatusClosed,
		activeTicketStatuses,
		olderThan,
	).Scan(&ids).Error
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// overdueQuery 选择当前时限已过且尚未提醒的工单。
func (r *TicketRepo) overdueQuery(ctx context.Context, now time.Time) *gorm.DB {
	return r.db.WithContext(ctx).
		Where("deadline_at < ? AND status IN ?", now, activeTicketStatuses).
		Where("overdue_notified_deadline IS DISTINCT FROM deadline_at")
}

func (r *TicketRepo) listOverdueIDs(ctx context.Context, now time.Time) ([]int64, error) {
	var ids []int64
	err := r.overdueQuery(ctx, now).Model(&model.Ticket{}).Pluck("id", &ids).Error
	return ids, err
}

// claimOverdue 重新检查资格并锁定本次时限，标记随通知事务一起提交。
func (r *TicketRepo) claimOverdue(ctx context.Context, id int64, now time.Time) (model.Ticket, bool, error) {
	var ticket model.Ticket
	res := r.overdueQuery(ctx, now).Model(&ticket).Where("id = ?", id).
		Clauses(clause.Returning{}).UpdateColumn("overdue_notified_deadline", gorm.Expr("deadline_at"))
	return ticket, res.RowsAffected > 0, res.Error
}

// =============================================================================
// TicketRecord
// =============================================================================

// CreateRecord 创建工单处理记录。
func (r *TicketRepo) CreateRecord(ctx context.Context, record *model.TicketRecord) error {
	return r.db.WithContext(ctx).Create(record).Error
}

// FindByTicketID 按工单 ID 查询全部处理记录。
func (r *TicketRepo) FindByTicketID(ctx context.Context, ticketID int64) ([]model.TicketRecord, error) {
	var records []model.TicketRecord
	err := r.db.WithContext(ctx).Where("ticket_id = ?", ticketID).Order("created_at ASC").Find(&records).Error
	if err != nil {
		return nil, err
	}
	return records, nil
}
