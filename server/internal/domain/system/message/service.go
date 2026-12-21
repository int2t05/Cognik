// Package message 站内消息业务逻辑（通知、已读标记、未读计数）。
package message

import (
	"context"
	"errors"
	"fmt"

	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"

	"gorm.io/gorm"
)

// MessageService 站内消息服务。
type MessageService struct {
	repo *MessageRepo
}

// NewMessageService 创建消息服务，未读数以数据库为准。
func NewMessageService(repo *MessageRepo) *MessageService {
	return &MessageService{repo: repo}
}

// =============================================================================
// 通知方法（被各业务 Service 调用）
// =============================================================================

// notify 将消息写入调用方选择的数据库连接。
func notify(ctx context.Context, repo *MessageRepo, userID int64, title, content, msgType, relatedType string, relatedID int64) error {
	return repo.Create(ctx, &model.Message{
		UserID: userID, Title: title, Content: content,
		Type: msgType, RelatedType: relatedType, RelatedID: relatedID,
	})
}

// NotifyTicket 将工单通知加入工单事务，消息写入失败时由调用方回滚。
func (s *MessageService) NotifyTicket(ctx context.Context, tx *gorm.DB, msgType string, ticketID, userID int64, ticketTitle string) error {
	var title, content string
	switch msgType {
	case model.MessageTypeTicketSupplement:
		title = "工单需补充信息"
		content = "您的工单需要补充更多信息，请尽快登录系统查看并补充相关材料。"
		if ticketTitle != "" {
			content = fmt.Sprintf("您的工单「%s」需要补充更多信息，请尽快登录系统查看并补充相关材料。", ticketTitle)
		}
	case model.MessageTypeTicketResolved:
		title = "工单已解决"
		content = fmt.Sprintf("您的工单「%s」已被标记为已解决，如有疑问请联系团队成员。", ticketTitle)
	case model.MessageTypeTicketClosed:
		title = "工单已关闭"
		content = fmt.Sprintf("您的工单「%s」已被关闭，如有需要请重新提交工单。", ticketTitle)
	case model.MessageTypeTicketOverdue:
		title = "工单处理超时"
		content = fmt.Sprintf("您的工单「%s」已超过处理时限，请尽快处理或重新提交。", ticketTitle)
	default:
		return fmt.Errorf("不支持的工单通知类型: %s", msgType)
	}
	return notify(ctx, NewMessageRepo(tx), userID, title, content, msgType, "ticket", ticketID)
}

// NotifyKnowledgeReviewed 通知文章作者审核结果。
func (s *MessageService) NotifyKnowledgeReviewed(ctx context.Context, tx *gorm.DB, articleID int64, articleTitle string, userID int64, approved bool, comment string) error {
	if approved {
		content := fmt.Sprintf("您的文章「%s」已通过审核，可前往发布。", articleTitle)
		return notify(ctx, NewMessageRepo(tx), userID, "文章审核通过", content, model.MessageTypeKnowledgeApproved, "knowledge_article", articleID)
	}
	content := fmt.Sprintf("您的文章「%s」已被驳回", articleTitle)
	if comment != "" {
		content += "，原因：" + comment
	}
	return notify(ctx, NewMessageRepo(tx), userID, "文章被驳回", content, model.MessageTypeKnowledgeRejected, "knowledge_article", articleID)
}

// =============================================================================
// 查询和操作
// =============================================================================

// ListMessages 分页查询用户消息列表，支持按 is_read/type 过滤。
func (s *MessageService) ListMessages(ctx context.Context, userID int64, page, pageSize int, filter MessageFilter) ([]model.Message, int64, error) {
	if userID <= 0 {
		return nil, 0, errcode.AppError{Code: errcode.ErrParam, Message: "无效的用户 ID"}
	}
	return s.repo.ListByUser(ctx, userID, page, pageSize, filter)
}

// MarkAsRead 将指定用户的消息标记为已读。
func (s *MessageService) MarkAsRead(ctx context.Context, id int64, userID int64) error {
	if userID <= 0 {
		return errcode.AppError{Code: errcode.ErrParam, Message: "无效的用户 ID"}
	}
	if err := s.repo.MarkAsRead(ctx, id, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errcode.AppError{Code: errcode.ErrNotFound, Message: "消息不存在"}
		}
		return err
	}
	return nil
}

// MarkAsReadAndCount 标记消息已读并返回最新未读计数。
func (s *MessageService) MarkAsReadAndCount(ctx context.Context, id int64, userID int64) (int64, error) {
	if err := s.MarkAsRead(ctx, id, userID); err != nil {
		return 0, err
	}
	return s.repo.CountUnread(ctx, userID)
}

// MarkAllRead 将用户所有未读消息标记为已读，返回操作影响的条数。
func (s *MessageService) MarkAllRead(ctx context.Context, userID int64) (int64, error) {
	if userID <= 0 {
		return 0, errcode.AppError{Code: errcode.ErrParam, Message: "无效的用户 ID"}
	}
	return s.repo.MarkAllRead(ctx, userID)
}

// CountUnread 查询指定用户的未读消息数。
func (s *MessageService) CountUnread(ctx context.Context, userID int64) (int64, error) {
	if userID <= 0 {
		return 0, errcode.AppError{Code: errcode.ErrParam, Message: "无效的用户 ID"}
	}
	return s.repo.CountUnread(ctx, userID)
}
