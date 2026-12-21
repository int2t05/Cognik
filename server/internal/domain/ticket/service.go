// Package ticket 实现工单领域业务逻辑：CRUD、状态机转换、处理记录管理。
// 依赖通过消费者接口注入，避免跨领域循环依赖。
package ticket

import (
	"cognik/internal/shared/pkg/identity"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"time"

	"cognik/internal/domain/system/audit"
	"cognik/internal/infra/runtime"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/dto/response"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// AppError 是 errcode.AppError 的类型别名，供本包内使用。
type AppError = errcode.AppError

// MessageNotifier 工单通知接口（消费者接口）。
type MessageNotifier interface {
	NotifyTicket(ctx context.Context, tx *gorm.DB, msgType string, ticketID, userID int64, ticketTitle string) error
}

// KnowledgeCandidateSaver 知识候选保存接口（消费者接口）。
type KnowledgeCandidateSaver interface {
	CreateArticle(ctx context.Context, req request.CreateArticleRequest, userID int64) (*model.KnowledgeArticle, error)
}

// FeedbackMarker 隐式反馈标记接口——工单创建后自动标记相关 AI 回答为"无帮助"。
type FeedbackMarker interface {
	MarkLastAssistantUnhelpful(ctx context.Context, sessionID int64) error
}

// TicketService 工单管理服务。
type TicketService struct {
	repo               *TicketRepo
	auditWriter        audit.AuditWriter
	txManager          runtime.TxManager
	msgSvc             MessageNotifier
	knowledgeCandidate KnowledgeCandidateSaver
	feedbackMarker     FeedbackMarker
}

// NewTicketService 创建 TicketService 实例。
func NewTicketService(repo *TicketRepo, auditWriter audit.AuditWriter, txManager runtime.TxManager, msgSvc MessageNotifier, knowledgeCandidate KnowledgeCandidateSaver, feedbackMarker FeedbackMarker) *TicketService {
	return &TicketService{repo: repo, auditWriter: auditWriter, txManager: txManager, msgSvc: msgSvc, knowledgeCandidate: knowledgeCandidate, feedbackMarker: feedbackMarker}
}

// =============================================================================
// CreateTicket
// =============================================================================

// CreateTicket 创建工单工单（status=Pending, source=Portal, ticket_no=TK-YYYYMMDD-NNNNNN）。
func (s *TicketService) CreateTicket(ctx context.Context, req request.CreateTicketRequest, userID int64) error {
	// 参数校验
	if strings.TrimSpace(req.Title) == "" {
		return AppError{Code: errcode.ErrParam, Message: "标题不能为空"}
	}
	if strings.TrimSpace(req.Description) == "" {
		return AppError{Code: errcode.ErrParam, Message: "描述不能为空"}
	}
	if strings.TrimSpace(req.ContactPhone) == "" {
		return AppError{Code: errcode.ErrParam, Message: "联系电话不能为空"}
	}

	// 生成唯一 ticket_no：日期 + crypto/rand 6 位随机数，唯一索引兜底。
	ticketNo, err := generateTicketNo()
	if err != nil {
		return AppError{Code: errcode.ErrUnknown, Message: "生成工单编号失败，请重试"}
	}

	// 序列化 Tags
	var tagsJSON datatypes.JSON
	if len(req.Tags) > 0 {
		tagsJSON = marshalTicketTags(req.Tags)
	}

	// 序列化 ChatContext（若提供）
	var chatCtxJSON datatypes.JSON
	if req.ChatContext != nil {
		raw, err := json.Marshal(req.ChatContext)
		if err != nil {
			return AppError{Code: errcode.ErrParam, Message: "序列化 chat_context 失败"}
		}
		chatCtxJSON = datatypes.JSON(raw)
	}

	ticket := &model.Ticket{
		TicketNo:     ticketNo,
		UserID:       userID,
		Title:        req.Title,
		Description:  req.Description,
		Tags:         tagsJSON,
		ContactPhone: req.ContactPhone,
		ContactEmail: req.ContactEmail,
		DeadlineAt:   req.DeadlineAt,
		ChatContext:  chatCtxJSON,
		Status:       model.TicketStatusPending,
		Source:       model.TicketSourcePortal,
	}

	if err := s.repo.Create(ctx, ticket); err != nil {
		return err
	}

	// 隐式反馈：带 ChatContext 时标记最后一条 AI 回答为"无帮助"，失败仅记日志。
	if req.ChatContext != nil && req.ChatContext.SessionID > 0 && s.feedbackMarker != nil {
		if err := s.feedbackMarker.MarkLastAssistantUnhelpful(ctx, req.ChatContext.SessionID); err != nil {
			slog.Warn("隐式反馈标记失败（工单已创建）", "session_id", req.ChatContext.SessionID, "ticket_no", ticketNo, "error", err)
		}
	}

	return nil
}

// CreateSystemTicket 系统自动创建的复核工单（无联系电话，Source=KnowledgeReview）。
// 由知识库服务在上传文件 / LLM 元数据补全时调用，标记需人工复核。失败仅记日志不阻断主流程。
// 例：CreateSystemTicket(ctx, SystemTicketRequest{Title:"【文档复核】xxx", RelatedArticleID:&id, Reason:"uploaded_document"})
func (s *TicketService) CreateSystemTicket(ctx context.Context, req request.SystemTicketRequest) error {
	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Description) == "" {
		return AppError{Code: errcode.ErrParam, Message: "标题和描述不能为空"}
	}

	ticketNo, err := generateTicketNo()
	if err != nil {
		return AppError{Code: errcode.ErrUnknown, Message: "生成工单编号失败"}
	}

	ticket := &model.Ticket{
		TicketNo:         ticketNo,
		UserID:           1, // 1=admin（系统自动工单归属于管理员，避免外键约束 fk_tickets_user 失败）
		Title:            req.Title,
		Description:      req.Description,
		Tags:             marshalTicketTags(req.Tags),
		Status:           model.TicketStatusPending,
		Source:           model.TicketSourceKnowledgeReview,
		RelatedArticleID: req.RelatedArticleID,
		RelatedKBID:      req.RelatedKBID,
	}
	if err := s.repo.Create(ctx, ticket); err != nil {
		return err
	}

	// 写处理记录：系统自动创建 + 触发原因
	record := &model.TicketRecord{
		TicketID:   ticket.ID,
		OperatorID: 0, // 0=系统
		Action:     "auto_created",
		Content:    req.Reason,
	}
	if err := s.repo.CreateRecord(ctx, record); err != nil {
		slog.Warn("系统工单处理记录写入失败（工单已创建）", "ticket_no", ticketNo, "error", err)
	}
	return nil
}

// CreateTurboTicket 将提案、Agent 处理记录与审计加入缺口提交事务。
func (s *TicketService) CreateTurboTicket(ctx context.Context, tx *gorm.DB, userID, kbID int64, title, question string) (int64, error) {
	number, err := generateTicketNo()
	if err != nil {
		return 0, err
	}
	item := model.Ticket{
		TicketNo: number, UserID: userID, RelatedKBID: &kbID, Source: model.TicketSourceTurbo,
		Status: model.TicketStatusPending, Title: title, Description: question,
	}
	repo := NewTicketRepo(tx)
	if err := repo.Create(ctx, &item); err != nil {
		return 0, err
	}
	if err := s.RecordTurboAction(ctx, tx, item.ID, "auto_created", "propose", "Turbo Agent 根据检索缺口提出"); err != nil {
		return 0, err
	}
	return item.ID, nil
}

// RecordTurboAction 用系统身份提交 Agent 的工单记录与审计。
func (s *TicketService) RecordTurboAction(ctx context.Context, tx *gorm.DB, id int64, action, auditAction, content string) error {
	if err := NewTicketRepo(tx).CreateRecord(ctx, &model.TicketRecord{TicketID: id, Action: action, Content: content}); err != nil {
		return err
	}
	return s.auditWriter.WriteWithTx(ctx, tx, 0, "ticket.turbo."+auditAction, "ticket", id, "")
}

// =============================================================================
// UpdateTicket / SupplementTicket
// =============================================================================

// UpdateTicket 编辑工单（仅工单人，仅 Pending/Processing 状态，仅更新非空字段）。
func (s *TicketService) UpdateTicket(ctx context.Context, id int64, userID int64, req request.UpdateTicketRequest) error {
	ticket, err := s.repo.FindByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AppError{Code: errcode.ErrNotFound, Message: "工单不存在"}
		}
		return err
	}

	if ticket.UserID != userID {
		return AppError{Code: errcode.ErrForbidden, Message: "仅工单人可编辑"}
	}
	if ticket.Status != model.TicketStatusPending && ticket.Status != model.TicketStatusProcessing {
		return AppError{Code: errcode.ErrParam, Message: "仅待处理或处理中的工单可编辑"}
	}

	// 仅更新非空字段
	fields := make(map[string]any)
	if req.Title != "" {
		fields["title"] = req.Title
	}
	if req.Description != "" {
		fields["description"] = req.Description
	}
	if req.ContactPhone != "" {
		fields["contact_phone"] = req.ContactPhone
	}
	if req.ContactEmail != "" {
		fields["contact_email"] = req.ContactEmail
	}
	if len(req.Tags) > 0 {
		fields["tags"] = marshalTicketTags(req.Tags)
	}
	// DeadlineAt：nil 不更新，非 nil 设置（PATCH 语义，不支持清空）
	if req.DeadlineAt != nil {
		fields["deadline_at"] = req.DeadlineAt
	}

	if len(fields) == 0 {
		return nil
	}
	topicChanged := (req.Title != "" && req.Title != ticket.Title) || (req.Description != "" && req.Description != ticket.Description)
	autoTopicChanged := ticket.Source == model.TicketSourceTurbo && topicChanged && ticket.TurboReview != "needs_attention"
	handoff := autoTopicChanged && ticket.RelatedArticleID != nil
	requeue := autoTopicChanged && ticket.RelatedArticleID == nil && ticket.TurboReview == "" && (ticket.Status == model.TicketStatusPending || ticket.TurboClaim != "")
	update := func(repo *TicketRepo) error {
		rows, err := repo.Update(ctx, ticket, fields)
		if err != nil {
			return err
		}
		if rows == 0 {
			return AppError{Code: errcode.ErrConflict, Message: "工单已变更，请刷新后重试"}
		}
		return nil
	}
	if !handoff && !requeue {
		return update(s.repo)
	}

	// 作废旧问题的领取凭证，防止复核、发布或索引收尾沿用旧结论。
	fields["turbo_claim"] = ""
	fields["turbo_ready_at"] = nil
	if requeue {
		fields["status"] = model.TicketStatusPending
		fields["turbo_attempts"] = 0
	} else {
		fields["turbo_review"] = "needs_attention"
	}
	return s.txManager.Transaction(ctx, func(tx *gorm.DB) error {
		if err := update(NewTicketRepo(tx)); err != nil {
			return err
		}
		if requeue {
			return s.RecordTurboAction(ctx, tx, id, "turbo_retry", "research_retry", "工单内容已更新，将按最新内容重新调研")
		}
		return s.RecordTurboAction(ctx, tx, id, "turbo_needs_attention", "needs_attention", "工单问题已变更，关联文章需人工核查")
	})
}

// SupplementTicket 补充工单信息（仅工单人，仅 NeedSupplement 状态，CAS 转 Processing，事务原子）。
func (s *TicketService) SupplementTicket(ctx context.Context, id int64, userID int64, req request.SupplementTicketRequest) error {
	ticket, err := s.repo.FindByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AppError{Code: errcode.ErrNotFound, Message: "工单不存在"}
		}
		return err
	}

	if ticket.UserID != userID {
		return AppError{Code: errcode.ErrForbidden, Message: "仅工单人可补充信息"}
	}

	if ticket.Status != model.TicketStatusNeedSupplement {
		return AppError{Code: errcode.ErrParam, Message: "仅需补充信息状态可补充"}
	}

	// 事务内原子执行：CreateRecord + UpdateStatus(CAS)
	return s.txManager.Transaction(ctx, func(tx *gorm.DB) error {
		txRepo := NewTicketRepo(tx)

		record := &model.TicketRecord{
			TicketID:   id,
			OperatorID: userID,
			Action:     model.TicketActionSupplement,
			Content:    req.Content,
		}
		if err := txRepo.CreateRecord(ctx, record); err != nil {
			return err
		}

		// CAS: 仅在 status=NeedSupplement 时更新为 Processing
		rows, err := txRepo.UpdateStatus(ctx, ticket, model.TicketStatusProcessing)
		if err != nil {
			return err
		}
		if rows == 0 {
			return AppError{Code: errcode.ErrParam, Message: "工单状态已变更，请刷新后重试"}
		}
		return nil
	})
}

// WithdrawTicket 用户撤回未处理工单（仅工单人、仅待处理态可撤回）。
// CAS: Pending→Withdrawn，创建撤回记录。
func (s *TicketService) WithdrawTicket(ctx context.Context, id int64, userID int64) error {
	ticket, err := s.repo.FindByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AppError{Code: errcode.ErrNotFound, Message: "工单不存在"}
		}
		return err
	}

	if ticket.UserID != userID {
		return AppError{Code: errcode.ErrForbidden, Message: "仅工单人可撤回"}
	}

	if ticket.Status != model.TicketStatusPending {
		return AppError{Code: errcode.ErrParam, Message: "仅待处理状态可撤回"}
	}

	return s.txManager.Transaction(ctx, func(tx *gorm.DB) error {
		txRepo := NewTicketRepo(tx)

		record := &model.TicketRecord{
			TicketID:   id,
			OperatorID: userID,
			Action:     model.TicketActionWithdraw,
			Content:    "用户撤回工单",
		}
		if err := txRepo.CreateRecord(ctx, record); err != nil {
			return err
		}

		// CAS: 仅在 status=Pending 时更新为 Withdrawn
		rows, err := txRepo.UpdateStatus(ctx, ticket, model.TicketStatusWithdrawn)
		if err != nil {
			return err
		}
		if rows == 0 {
			return AppError{Code: errcode.ErrParam, Message: "工单状态已变更，请刷新后重试"}
		}
		return nil
	})
}

// =============================================================================
// UpdateStatus
// =============================================================================

// UpdateStatus 执行工单状态转换（CAS 防并发，每次转换创建 TicketRecord）。
// Pending→Processing / Processing→NeedSupplement(count<3) / Processing→Resolved / 非Closed/Resolved→Closed
func (s *TicketService) UpdateStatus(ctx context.Context, id int64, operatorID int64, req request.UpdateTicketStatusRequest) error {
	ticket, err := s.repo.FindByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AppError{Code: errcode.ErrNotFound, Message: "工单不存在"}
		}
		return err
	}

	var newStatus int16
	var noticeType string

	switch req.Action {
	case model.TicketActionStart:
		if ticket.Status != model.TicketStatusPending {
			return AppError{Code: errcode.ErrParam, Message: "仅待处理状态可开始处理"}
		}
		newStatus = model.TicketStatusProcessing

	case model.TicketActionRequestInfo:
		if ticket.Status != model.TicketStatusProcessing {
			return AppError{Code: errcode.ErrParam, Message: "仅处理中状态可请求补充信息"}
		}
		newStatus = model.TicketStatusNeedSupplement
		noticeType = model.MessageTypeTicketSupplement

	case model.TicketActionResolve:
		if ticket.Status != model.TicketStatusProcessing {
			return AppError{Code: errcode.ErrParam, Message: "仅处理中状态可解决"}
		}
		newStatus = model.TicketStatusResolved
		noticeType = model.MessageTypeTicketResolved

	case model.TicketActionClose:
		// 已关闭不允许重复关闭；已解决不允许回退为关闭
		if ticket.Status == model.TicketStatusClosed {
			return AppError{Code: errcode.ErrParam, Message: "工单已关闭，无需重复操作"}
		}
		if ticket.Status == model.TicketStatusResolved {
			return AppError{Code: errcode.ErrParam, Message: "已解决的工单不允许关闭"}
		}
		if !slices.Contains(activeTicketStatuses, ticket.Status) {
			return AppError{Code: errcode.ErrParam, Message: "仅未完结的工单可关闭"}
		}
		newStatus = model.TicketStatusClosed
		noticeType = model.MessageTypeTicketClosed

	default:
		return AppError{Code: errcode.ErrParam, Message: "不支持的操作类型: " + req.Action}
	}

	// 状态、处理记录、审计和站内消息一同提交。
	err = s.txManager.Transaction(ctx, func(tx *gorm.DB) error {
		txRepo := NewTicketRepo(tx)

		// CAS 防并发
		rows, err := txRepo.UpdateStatus(ctx, ticket, newStatus)
		if err != nil {
			return err
		}
		if rows == 0 {
			return AppError{Code: errcode.ErrParam, Message: "工单状态已变更，请刷新后重试"}
		}
		if req.Action == model.TicketActionRequestInfo {
			ok, err := txRepo.IncrementSupplementCount(ctx, id)
			if err != nil {
				return err
			}
			if !ok {
				return AppError{Code: errcode.ErrParam, Message: "补充信息次数已达上限（3次）"}
			}
		}

		record := &model.TicketRecord{
			TicketID:   id,
			OperatorID: operatorID,
			Action:     req.Action,
			Content:    req.Result,
		}
		if err := txRepo.CreateRecord(ctx, record); err != nil {
			return err
		}
		// 审计日志（同事务）
		if err := s.auditWriter.WriteWithTx(ctx, tx, operatorID, "ticket."+req.Action, "ticket", id, ""); err != nil {
			return err
		}
		if noticeType != "" && s.msgSvc != nil {
			return s.msgSvc.NotifyTicket(ctx, tx, noticeType, id, ticket.UserID, ticket.Title)
		}
		return nil
	})
	if err != nil {
		return err
	}

	slog.Info("工单状态变更", "ticket_id", id, "action", req.Action,
		"from", ticket.Status, "to", newStatus, "operator", operatorID)
	return nil
}

// =============================================================================
// AddRecord
// =============================================================================

// AddRecord 添加处理记录（不影响状态，action 白名单校验，detail 校验 JSON）。
func (s *TicketService) AddRecord(ctx context.Context, id int64, operatorID int64, req request.CreateTicketRecordRequest) error {
	if !isValidRecordAction(req.Action) {
		return AppError{Code: errcode.ErrParam, Message: "不支持的记录类型: " + req.Action}
	}

	_, err := s.repo.FindByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AppError{Code: errcode.ErrNotFound, Message: "工单不存在"}
		}
		return err
	}

	var detailJSON datatypes.JSON
	if req.Detail != "" {
		if !isValidJSON(req.Detail) {
			return AppError{Code: errcode.ErrParam, Message: "detail 不是合法的 JSON"}
		}
		detailJSON = datatypes.JSON(req.Detail)
	}

	record := &model.TicketRecord{
		TicketID:   id,
		OperatorID: operatorID,
		Action:     req.Action,
		Content:    req.Content,
		Detail:     detailJSON,
	}
	return s.repo.CreateRecord(ctx, record)
}

// =============================================================================
// ListByUser / ListAll / GetDetail
// =============================================================================

// ListByUser 分页查询当前用户的工单列表（status=-1 不过滤）。
func (s *TicketService) ListByUser(ctx context.Context, userID int64, page, pageSize int, keyword string, status int) (*response.TicketListResponse, error) {
	tickets, total, err := s.repo.ListByUser(ctx, userID, page, pageSize, keyword, status)
	if err != nil {
		return nil, err
	}

	items := make([]response.TicketItem, len(tickets))
	for i, t := range tickets {
		items[i] = toTicketItem(&t)
	}

	return &response.TicketListResponse{
		Tickets: items,
		Total:   total,
	}, nil
}

// ListAll 分页查询全部工单（status=-1 不过滤）。
func (s *TicketService) ListAll(ctx context.Context, status, page, pageSize int, keyword string) (*response.TicketListResponse, error) {
	tickets, total, err := s.repo.ListAll(ctx, status, page, pageSize, keyword)
	if err != nil {
		return nil, err
	}

	items := make([]response.TicketItem, len(tickets))
	for i, t := range tickets {
		items[i] = toTicketItem(&t)
	}

	return &response.TicketListResponse{
		Tickets: items,
		Total:   total,
	}, nil
}

// GetDetail 获取工单详情（含处理记录时间线）。userID>0 做所有权检查，=0 跳过（后台）。
func (s *TicketService) GetDetail(ctx context.Context, id int64, userID int64) (*response.TicketDetailResponse, error) {
	ticket, err := s.repo.FindByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, AppError{Code: errcode.ErrNotFound, Message: "工单不存在"}
		}
		return nil, err
	}

	if userID > 0 && ticket.UserID != userID {
		return nil, AppError{Code: errcode.ErrForbidden, Message: "无权查看此工单"}
	}

	records := make([]response.TicketRecordItem, len(ticket.TicketRecords))
	for i, r := range ticket.TicketRecords {
		records[i] = response.TicketRecordItem{
			ID:         r.ID,
			TicketID:   r.TicketID,
			OperatorID: r.OperatorID,
			Action:     r.Action,
			Content:    r.Content,
			Detail:     string(r.Detail),
			CreatedAt:  r.CreatedAt.Format("2006-01-02 15:04:05"),
		}
	}

	detail := &response.TicketDetailResponse{
		TicketItem: toTicketItem(ticket),
	}
	detail.Description = ticket.Description
	detail.ContactEmail = ticket.ContactEmail
	detail.Records = records

	// 反序列化标签
	if len(ticket.Tags) > 0 {
		detail.Tags = unmarshalTicketTags(ticket.Tags)
	}

	return detail, nil
}

// =============================================================================
// 辅助函数
// =============================================================================

// toTicketItem 将 model.Ticket 转换为 TicketItem。
func toTicketItem(t *model.Ticket) response.TicketItem {
	submitterName := ""
	if t.User.ID != 0 {
		submitterName = t.User.RealName
	}

	return response.TicketItem{
		ID:               t.ID,
		TicketNo:         t.TicketNo,
		UserID:           t.UserID,
		SubmitterName:    submitterName,
		Title:            t.Title,
		Tags:             unmarshalTicketTags(t.Tags),
		ContactPhone:     t.ContactPhone,
		Status:           t.Status,
		StatusText:       model.TicketStatusText(t.Status),
		SupplementCount:  t.SupplementCount,
		Source:           t.Source,
		RelatedArticleID: t.RelatedArticleID,
		RelatedKBID:      t.RelatedKBID,
		DeadlineAt:       formatTimePtr(t.DeadlineAt),
		CreatedAt:        t.CreatedAt.Format("2006-01-02 15:04:05"),
		UpdatedAt:        t.UpdatedAt.Format("2006-01-02 15:04:05"),
	}
}

// formatTimePtr 将可空时间指针格式化为字符串指针，nil 返回 nil。
func formatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format("2006-01-02 15:04:05")
	return &s
}

// marshalTicketTags 将标签切片序列化为 JSON。
func marshalTicketTags(items []string) datatypes.JSON {
	if len(items) == 0 {
		return datatypes.JSON("[]")
	}
	data, err := json.Marshal(items)
	if err != nil {
		return datatypes.JSON("[]")
	}
	return datatypes.JSON(data)
}

// unmarshalTicketTags 将 JSON 反序列化为标签切片。
func unmarshalTicketTags(data datatypes.JSON) []string {
	if len(data) == 0 {
		return nil
	}
	var result []string
	if err := json.Unmarshal(data, &result); err != nil {
		return nil
	}
	return result
}

// =============================================================================
// AutoClose（定时任务 — Scheduler 调用）
// =============================================================================

// AutoClose 自动关闭超期工单（Scheduler 调用，事务内 UPDATE + TicketRecord）。
func (s *TicketService) AutoClose(ctx context.Context, olderThan time.Time) (int64, error) {
	var closedCount int64

	err := s.txManager.Transaction(ctx, func(tx *gorm.DB) error {
		txRepo := NewTicketRepo(tx)

		ids, err := txRepo.AutoCloseTickets(ctx, olderThan)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}

		now := time.Now()
		for _, id := range ids {
			if err := tx.Create(&model.TicketRecord{
				TicketID: id, OperatorID: 0, Action: "auto_close",
				Content: "系统自动关闭：工单超过 7 天未完结", CreatedAt: now,
			}).Error; err != nil {
				return fmt.Errorf("写入自动关闭工单 %d 的处理记录失败: %w", id, err)
			}
			if err := s.auditWriter.WriteWithTx(ctx, tx, 0, "ticket.auto_close", "ticket", id, ""); err != nil {
				return fmt.Errorf("写入自动关闭工单 %d 的审计失败: %w", id, err)
			}
		}

		closedCount = int64(len(ids))
		return nil
	})

	if err != nil {
		return 0, err
	}
	return closedCount, nil
}

// ScanOverdueTickets 为每次处理时限发送一次提醒，并返回新增消息数。
func (s *TicketService) ScanOverdueTickets(ctx context.Context, now time.Time) (int64, error) {
	if s.msgSvc == nil {
		return 0, nil
	}
	ids, err := s.repo.listOverdueIDs(ctx, now)
	if err != nil {
		return 0, err
	}
	var notified int64
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return notified, err
		}
		var sent bool
		err := s.txManager.Transaction(ctx, func(tx *gorm.DB) error {
			ticket, claimed, err := NewTicketRepo(tx).claimOverdue(ctx, id, now)
			if err != nil || !claimed {
				return err
			}
			if err := s.msgSvc.NotifyTicket(ctx, tx, model.MessageTypeTicketOverdue, id, ticket.UserID, ticket.Title); err != nil {
				return err
			}
			sent = true
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				return notified, ctx.Err()
			}
			slog.Warn("超时通知发送失败", "ticket_id", id, "error", err)
			continue
		}
		if sent {
			notified++
		}
	}
	return notified, nil
}

// =============================================================================
// CreateKnowledgeCandidate
// =============================================================================

// CreateKnowledgeCandidate 从工单内容生成知识库候选文章。
func (s *TicketService) CreateKnowledgeCandidate(ctx context.Context, id int64, kbID int64, userID int64) error {
	detail, err := s.GetDetail(ctx, id, 0)
	if err != nil {
		return err
	}

	// 结构化知识候选：标题 / 详细描述 / 解决方案（待人工补充），标签与工单互通
	content := fmt.Sprintf("## 标题\n%s\n\n## 详细描述\n%s\n\n## 解决方案\n> 请根据实际情况补充解决方案",
		detail.Title, detail.Description)
	articleReq := request.CreateArticleRequest{
		KBID:    kbID,
		Title:   "工单经验 - " + detail.Title,
		Content: content,
		Tags:    detail.Tags,
	}

	if s.knowledgeCandidate == nil {
		return AppError{Code: errcode.ErrUnknown, Message: "知识库服务未初始化"}
	}
	if _, err := s.knowledgeCandidate.CreateArticle(identity.WithLibrary(ctx, 0), articleReq, userID); err != nil {
		return err
	}

	slog.Info("从工单创建知识候选", "ticket_id", id, "kb_id", kbID, "operator", userID)
	return nil
}

// =============================================================================
// 工具函数
// =============================================================================

// generateTicketNo 生成工单编号 TK-YYYYMMDD-NNNNNN（crypto/rand 6 位随机数）。
func generateTicketNo() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("TK-%s-%06d", time.Now().Format("20060102"), n.Int64()), nil
}

// isValidJSON 校验字符串是否为合法 JSON。
func isValidJSON(s string) bool {
	var js json.RawMessage
	return json.Unmarshal([]byte(s), &js) == nil
}

// validRecordActions 处理记录 action 白名单。
var validRecordActions = map[string]bool{
	"note":     true,
	"callback": true,
	"escalate": true,
}

func isValidRecordAction(action string) bool {
	return validRecordActions[action]
}

// BatchDelete 批量删除工单（含关联处理记录）。
func (s *TicketService) BatchDelete(ctx context.Context, ids []int64) (int64, error) {
	return s.repo.BatchDelete(ctx, ids)
}

// BatchCloseResult 批量关闭单项结果。
type BatchCloseResult struct {
	ID       int64  `json:"id"`
	Success  bool   `json:"success"`
	ErrorMsg string `json:"error_msg"`
}

// BatchClose 批量关闭工单，逐条复用单条 close 逻辑（CAS+Record+审计+消息），部分失败不影响其他。
func (s *TicketService) BatchClose(ctx context.Context, ids []int64, operatorID int64) []BatchCloseResult {
	results := make([]BatchCloseResult, len(ids))
	for i, id := range ids {
		err := s.UpdateStatus(ctx, id, operatorID, request.UpdateTicketStatusRequest{Action: model.TicketActionClose})
		results[i] = BatchCloseResult{ID: id}
		if err != nil {
			results[i].ErrorMsg = errcode.ExtractErrMsg(err)
			continue
		}
		results[i].Success = true
	}
	return results
}
