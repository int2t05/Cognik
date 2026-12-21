// Package session Agent 对话业务逻辑（会话生命周期 + Agent 事件编排）。
//
// 数据存储用独立 SQLite（agent/store），与业务 PostgreSQL 隔离。
// 消息用 parts 数组模型（对标 AI SDK UIMessage.parts）。
package session

import (
	"cognik/internal/shared/pkg/identity"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/store"
	"cognik/internal/infra/runtime"
	"cognik/internal/shared/pkg/errcode"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const fallbackAIUnavailable = "当前 AI 服务暂不可用，请提交工单由人工处理"
const generationTimeout = 10 * time.Minute
const defaultHistoryLimit = 10

// StreamEvent SSE 流式事件（网关交付的事件单元）。
type StreamEvent struct {
	Type      string          `json:"type"`              // reasoning | token | tool_call | tool_result | done | error
	Seq       int             `json:"seq"`               // 网关游标对齐
	Content   string          `json:"content,omitempty"` // token / reasoning / 工具参数 / 工具结果
	ID        string          `json:"id,omitempty"`      // 工具调用 ID
	Label     string          `json:"label,omitempty"`   // 工具名
	TaskID    string          `json:"task_id,omitempty"` // 子 Agent 来源 task ID（空=主 Agent；非空=子 Agent 事件）
	Error     string          `json:"error,omitempty"`   // 错误信息
	MessageID int64           `json:"message_id,omitempty"`
	Snapshot  *store.Message  `json:"snapshot,omitempty"`
	Metadata  *StreamDoneMeta `json:"metadata,omitempty"`
}

// StreamDoneMeta done 事件的元数据。
type StreamDoneMeta struct {
	ThreadID           int64  `json:"thread_id"`
	Question           string `json:"question"`
	Answer             string `json:"answer"`
	CreatedAt          string `json:"created_at"`
	UserMessageID      int64  `json:"user_message_id,omitempty"`
	AssistantMessageID int64  `json:"assistant_message_id,omitempty"`
}

// ChatService Agent 对话服务。
type ChatService struct {
	checkLibrary       func(context.Context, int64) error
	store              store.ChatStore    // SQLite 对话数据存储
	agentRunner        *agent.AgentRunner // 事件生产者（ReAct 循环）
	gateway            *runtime.Gateway[StreamEvent]
	onSessionEnd       func(ctx context.Context, threadID int64) error // 会话结束钩子（记忆提取，best-effort）
	checkResumeAccess  func(context.Context, int64, string) error
	recordKnowledgeGap agent.KnowledgeGapRecorder
	extractTurnMemory  func(context.Context, string, int64, string, string) error
	historyLimit       int
}

// ChatServiceOption 函数选项模式。
type ChatServiceOption func(*ChatService)

// WithHistoryLimit 设置新一轮提问最多读取多少条历史消息。
func WithHistoryLimit(limit int) ChatServiceOption {
	return func(s *ChatService) {
		if limit > 0 {
			s.historyLimit = limit
		}
	}
}

// WithSessionEndHook 设置会话成功删除后的记忆提取钩子。
func WithSessionEndHook(fn func(ctx context.Context, threadID int64) error) ChatServiceOption {
	return func(s *ChatService) { s.onSessionEnd = fn }
}

// WithResumeAccessCheck 校验中断回复的原登录会话是否仍然有效。
func WithResumeAccessCheck(check func(context.Context, int64, string) error) ChatServiceOption {
	return func(s *ChatService) { s.checkResumeAccess = check }
}

// WithKnowledgeGapRecorder 为互动对话注入知识缺口采集入口。
func WithKnowledgeGapRecorder(record agent.KnowledgeGapRecorder) ChatServiceOption {
	return func(s *ChatService) { s.recordKnowledgeGap = record }
}

// NewChatService 创建 ChatService。
func NewChatService(store store.ChatStore, agentRunner *agent.AgentRunner, gateway *runtime.Gateway[StreamEvent], opts ...ChatServiceOption) *ChatService {
	s := &ChatService{
		store:        store,
		agentRunner:  agentRunner,
		gateway:      gateway,
		historyLimit: defaultHistoryLimit,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// CreateThread 创建对话线程。
func (s *ChatService) CreateThread(ctx context.Context, userID int64, title string) (*store.Thread, error) {
	if s.store == nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "服务未初始化"}
	}
	id, _ := identity.Library(ctx)
	if err := s.authorizeLibrary(ctx, userID, id); err != nil {
		return nil, err
	}
	thread, err := s.store.CreateThread(ctx, userID, title)
	if err != nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "创建会话失败"}
	}
	return thread, nil
}

// ListThreads 列出用户的对话线程。
func (s *ChatService) ListThreads(ctx context.Context, userID int64) ([]store.Thread, error) {
	if s.store == nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "服务未初始化"}
	}
	threads, err := s.store.ListThreads(ctx, userID)
	if err != nil {
		return nil, err
	}
	allowed := map[int64]bool{0: true}
	visible := threads[:0]
	for _, thread := range threads {
		id := thread.LibraryID
		if _, seen := allowed[id]; !seen {
			allowed[id] = s.authorizeLibrary(ctx, userID, id) == nil
		}
		if allowed[id] {
			visible = append(visible, thread)
		}
	}
	return visible, nil
}

// GetThreadDetail 获取线程详情（含消息）。
func (s *ChatService) GetThreadDetail(ctx context.Context, threadID, userID int64) (*ThreadDetail, error) {
	if s.store == nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "服务未初始化"}
	}
	thread, err := s.authorizedThread(ctx, threadID, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
		}
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "加载会话失败"}
	}
	msgs, err := s.store.ListMessages(ctx, threadID)
	if err != nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "加载消息失败"}
	}
	var usage store.ModelUsage
	for _, msg := range msgs {
		usage.Calls += msg.ModelUsage.Calls
		usage.ReportedCalls += msg.ModelUsage.ReportedCalls
		usage.InputTokens += msg.ModelUsage.InputTokens
		usage.OutputTokens += msg.ModelUsage.OutputTokens
		usage.CacheReportedCalls += msg.ModelUsage.CacheReportedCalls
		usage.CachedInputTokens += msg.ModelUsage.CachedInputTokens
		usage.UncachedInputTokens += msg.ModelUsage.UncachedInputTokens
	}
	return &ThreadDetail{Thread: *thread, Messages: msgs, ModelUsage: usage}, nil
}

// SetFeedback 保存当前用户对已完成回答的反馈。
func (s *ChatService) SetFeedback(ctx context.Context, threadID, messageID, userID int64, feedback int16) error {
	if feedback < store.FeedbackNone || feedback > store.FeedbackUnhelpful {
		return errcode.AppError{Code: errcode.ErrParam, Message: "无效的反馈值"}
	}
	if s.store == nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "服务未初始化"}
	}
	if _, err := s.authorizedThread(ctx, threadID, userID); err != nil {
		return errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
	}
	err := s.store.SetFeedback(ctx, threadID, messageID, userID, feedback)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errcode.AppError{Code: errcode.ErrNotFound, Message: "可反馈的回答不存在"}
	}
	return err
}

// DeleteThread 删除当前用户的线程，成功后触发记忆提取。
func (s *ChatService) DeleteThread(ctx context.Context, threadID, userID int64) error {
	if s.store == nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "服务未初始化"}
	}
	thread, lookupErr := s.authorizedThread(ctx, threadID, userID)
	if lookupErr != nil {
		return errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
	}
	if err := s.store.DeleteThread(ctx, threadID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
		}
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "删除会话失败"}
	}
	if s.gateway != nil {
		s.gateway.Cancel(strconv.FormatInt(threadID, 10))
	}
	if thread.LibraryID == 0 && s.onSessionEnd != nil {
		if err := s.onSessionEnd(agent.WithUserID(ctx, userID), threadID); err != nil {
			slog.Warn("会话记忆提取失败", "thread_id", threadID, "error", err)
		}
	}
	return nil
}

// UpdateThread 更新线程标题。
func (s *ChatService) UpdateThread(ctx context.Context, threadID, userID int64, title string) error {
	if s.store == nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "服务未初始化"}
	}
	thread, err := s.authorizedThread(ctx, threadID, userID)
	if err != nil {
		return errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
	}
	thread.Title = title
	return s.store.UpdateThread(ctx, thread)
}

// StreamChat 发送消息并以 SSE 流式返回 Agent 回答。
func (s *ChatService) StreamChat(ctx context.Context, threadID int64, question string, userID int64, authSessionID string) ([]StreamEvent, <-chan StreamEvent, func(), error) {
	if strings.TrimSpace(question) == "" {
		return nil, nil, nil, errcode.AppError{Code: errcode.ErrParam, Message: "问题不能为空"}
	}
	if s.agentRunner == nil {
		return nil, nil, nil, errcode.AppError{Code: errcode.ErrAIUnavailable, Message: fallbackAIUnavailable}
	}
	if s.store == nil {
		return nil, nil, nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "服务未初始化"}
	}

	target, err := s.authorizedThread(ctx, threadID, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
		}
		return nil, nil, nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "加载会话失败"}
	}

	// 先取得生成权，避免并发请求留下后来被拒绝的提问和回复占位。
	runID := strconv.FormatInt(threadID, 10)
	turnID, err := uuid.NewRandom()
	if err != nil {
		return nil, nil, nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "创建会话轮次失败"}
	}
	turnIdentity := agent.WithTurnID(agent.WithSessionID(agent.WithUserID(identity.WithLibrary(context.Background(), target.LibraryID), userID), runID), turnID.String())
	gctx, cancel := context.WithTimeout(agent.WithLibraryCheck(turnIdentity, s.checkLibrary), generationTimeout)
	if err := s.gateway.Start(runID, cancel); err != nil {
		cancel()
		return nil, nil, nil, errcode.AppError{Code: errcode.ErrConflict, Message: err.Error()}
	}
	started := false
	defer func() {
		if !started {
			cancel()
			s.gateway.Finish(runID)
		}
	}()

	// 保存用户消息
	userParts, _ := store.PartsToJSON([]store.MessagePart{
		{Type: store.PartText, Content: question},
	})
	userMsg := &store.Message{
		ThreadID: threadID, Role: "user", Parts: userParts,
		Status: store.MessageStatusCompleted,
	}
	// 创建 assistant 占位消息（parts 空数组，streaming 中累积）
	assistantMsg := &store.Message{
		ThreadID: threadID, Role: "assistant", Parts: "[]",
		Status:        store.MessageStatusGenerating,
		LastSeq:       -1,
		TurnID:        turnID.String(),
		AuthSessionID: authSessionID,
	}
	history, err := s.store.SaveTurn(ctx, threadID, userID, truncateRunes(question, 50), s.historyLimit, userMsg, assistantMsg)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
		}
		return nil, nil, nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "保存对话消息失败"}
	}
	input := s.buildAgentInput(history, question)

	replay, ch, unsub, ok := s.gateway.Subscribe(runID, 0)
	if !ok {
		return nil, nil, nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "订阅生成失败"}
	}
	started = true
	if userMsg.LocalOnly {
		gctx = agent.WithLocalKnowledge(gctx)
	}
	gctx = s.withExecutionRecording(gctx, threadID, assistantMsg.ID)
	go func() {
		defer cancel()
		s.runAgent(gctx, runID, threadID, userMsg.ID, assistantMsg, question, input)
	}()
	return replay, ch, unsub, nil
}

// withExecutionRecording 绑定同一回复的模型步骤和工具结果。
func (s *ChatService) withExecutionRecording(ctx context.Context, threadID, replyID int64) context.Context {
	if s.recordKnowledgeGap != nil {
		ctx = agent.WithKnowledgeGapRecorder(ctx, s.recordKnowledgeGap)
	}
	ctx = agent.WithToolAuditor(ctx, s.auditToolCalls(threadID, replyID))
	ctx = llm.WithUsageRecorder(ctx, func(ctx context.Context, tokens *llm.TokenUsage) {
		usage := store.ModelUsage{Calls: 1}
		if tokens != nil {
			usage.ReportedCalls = 1
			usage.InputTokens, usage.OutputTokens = tokens.InputTokens, tokens.OutputTokens
			if tokens.CachedInputTokens != nil {
				usage.CacheReportedCalls = 1
				usage.CachedInputTokens = *tokens.CachedInputTokens
				usage.UncachedInputTokens = tokens.InputTokens - *tokens.CachedInputTokens
			}
		}
		// 一次已发生的调用即使被取消，也应记录已收到的用量。
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := s.store.AddModelUsage(writeCtx, replyID, usage); err != nil {
			slog.Warn("保存模型用量失败", "reply_id", replyID, "error", err)
		}
	})
	ctx = agent.WithTaskDispatchRecorder(ctx, func(ctx context.Context, task agent.PendingTask, arguments string) error {
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return s.store.SaveTaskDispatch(writeCtx, store.TaskDispatch{
			ReplyID: replyID, InvocationID: task.InvocationID, TaskID: task.ID, ToolCallID: task.ToolCallID, Arguments: arguments,
		})
	})
	ctx = agent.WithBudgetRecorder(ctx, func(ctx context.Context, state agent.BudgetState) error {
		charged, err := json.Marshal(state.ChargedTools)
		if err != nil {
			return err
		}
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return s.store.SaveTurnBudget(writeCtx, store.TurnBudget{
			ReplyID: replyID, TokensLeft: state.TokensLeft, ToolsLeft: state.ToolsLeft, ChargedTools: string(charged),
		})
	})
	ctx = agent.WithTaskResultRecorder(ctx, func(ctx context.Context, invocationID, taskID, status, result string) error {
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return s.store.SaveTaskOutcome(writeCtx, store.TaskOutcome{
			ReplyID: replyID, InvocationID: invocationID, TaskID: taskID, Status: status, Result: result,
		})
	})
	return agent.WithModelStepRecorder(ctx, s.recordModelStep(replyID))
}

// recordModelStep 保存工具计划和模型实际收到的输入。恢复内容仅写入本地 SQLite。
func (s *ChatService) recordModelStep(replyID int64) agent.ModelStepRecorder {
	return func(ctx context.Context, invocationID string, step agent.ModelStep) error {
		requestJSON, err := json.Marshal(step.Input)
		if err != nil {
			return err
		}
		outputJSON, err := json.Marshal(step.Output)
		if err != nil {
			return err
		}
		pendingJSON, err := json.Marshal(step.Pending)
		if err != nil {
			return err
		}
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err = s.store.SaveModelStep(writeCtx, store.ModelStep{
			ReplyID: replyID, InvocationID: invocationID, Step: step.Number, Input: string(requestJSON), Message: string(outputJSON),
			PendingTasks: string(pendingJSON), CanResume: true, TokensLeft: -1, ToolsLeft: -1,
		})
		if err != nil {
			slog.Warn("保存模型步骤失败", "reply_id", replyID, "step", step.Number, "error", err)
		}
		return err
	}
}

// auditToolCalls 在当前回复下记录工具开始与结束。取消生成后，终态仍可写入。
func (s *ChatService) auditToolCalls(threadID, replyID int64) agent.ToolAuditor {
	return func(ctx context.Context, tool, invocationID, parentID string) (func(agent.ToolCompletion) error, error) {
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		id, err := s.store.BeginToolCall(writeCtx, store.ToolCallTrace{
			ThreadID: threadID, ReplyID: replyID, Tool: tool,
			InvocationID: invocationID, ParentInvocationID: parentID,
		})
		cancel()
		if err != nil {
			slog.Warn("登记工具调用失败", "thread_id", threadID, "reply_id", replyID, "error", err)
			return nil, err
		}
		return s.finishToolCall(ctx, id), nil
	}
}

func (s *ChatService) finishToolCall(ctx context.Context, id int64) func(agent.ToolCompletion) error {
	return func(completion agent.ToolCompletion) error {
		completeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err := s.store.FinishToolCall(completeCtx, id, string(completion.Status), completion.Result)
		if err != nil {
			slog.Warn("保存工具调用结果失败", "tool_call_id", id, "error", err)
		}
		return err
	}
}

// ToolCallPage 返回当前会话的一页工具状态记录。
type ToolCallPage struct {
	ModelUsage  *store.ModelUsage     `json:"model_usage,omitempty"`
	Items       []store.ToolCallTrace `json:"items"`
	NextAfterID *int64                `json:"next_after_id"`
}

// ListToolCalls 校验会话归属后读取工具记录。
func (s *ChatService) ListToolCalls(ctx context.Context, threadID, userID, afterID int64, limit int) (*ToolCallPage, error) {
	if afterID < 0 || limit < 0 || limit > 100 {
		return nil, errcode.AppError{Code: errcode.ErrParam, Message: "无效的分页参数"}
	}
	if limit == 0 {
		limit = 20
	}
	if s.store == nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "服务未初始化"}
	}
	if _, err := s.authorizedThread(ctx, threadID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
		}
		return nil, err
	}
	items, err := s.store.ListToolCalls(ctx, threadID, afterID, limit+1)
	if err != nil {
		return nil, err
	}
	page := &ToolCallPage{Items: items}
	if afterID == 0 {
		usage, err := s.store.ThreadUsage(ctx, threadID)
		if err != nil {
			return nil, err
		}
		page.ModelUsage = &usage
	}
	if len(items) > limit {
		page.Items = items[:limit]
		id := items[limit-1].ID
		page.NextAfterID = &id
	}
	return page, nil
}

// ThreadDetail 线程详情（含消息）。
type ThreadDetail struct {
	store.Thread
	Messages   []store.Message  `json:"messages"`
	ModelUsage store.ModelUsage `json:"model_usage"`
}

// buildAgentInput 从历史消息 + 当前问题构建 llm.Message 输入。
// 从 parts 数组提取 text 部分作为对话内容。
func (s *ChatService) buildAgentInput(msgs []store.Message, question string) []*llm.Message {
	input := make([]*llm.Message, 0, len(msgs)+1)
	for _, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		content, err := store.MessageText(m.Parts)
		if err != nil || content == "" {
			continue
		}
		role := llm.RoleType(m.Role)
		input = append(input, &llm.Message{Role: role, Content: content})
	}
	input = append(input, llm.UserMessage(question))
	return input
}

// runAgent Agent 事件循环 → gateway.Publish + parts 累积落库。
// detached goroutine：客户端断开仍跑完 + 落库。
func (s *ChatService) runAgent(gctx context.Context, runID string, threadID, userMsgID int64, reply *store.Message, question string, input []*llm.Message) {
	defer s.gateway.Finish(runID)
	gctx = agent.WithQuestionScope(gctx, question)

	assistantID := reply.ID
	parts, _ := store.ParseParts(reply.Parts)
	var answer string
	for _, part := range parts {
		if part.Type == store.PartText {
			answer += part.Content
		}
	}
	retrievalConfidence := reply.RetrievalConfidence
	currentStep := 0
	appendPart := func(part store.MessagePart) {
		part.Step = currentStep
		parts = append(parts, part)
	}
	// taskID → tool_call part 下标（子 Agent 事件归入对应 dispatch_subagent 卡片）。
	taskParts := make(map[string]int)
	// 快照与网关共用同一序号。先落库再发送需要检查点的事件。
	const persistEvery = 10
	nextSeq := reply.LastSeq + 1
	publish := func(evt StreamEvent) {
		evt.MessageID = assistantID
		s.gateway.Publish(runID, evt)
		nextSeq++
	}
	persistParts := func(status, errMessage string) error {
		partsJSON, _ := store.PartsToJSON(parts)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var memoryQuestionID int64
		if kb, _ := identity.Library(gctx); kb == 0 && status == store.MessageStatusCompleted && s.extractTurnMemory != nil {
			memoryQuestionID = userMsgID
		}
		return s.store.UpdateMessage(ctx, &store.Message{
			ID:                  assistantID,
			ThreadID:            threadID,
			Parts:               partsJSON,
			Status:              status,
			Error:               errMessage,
			LastSeq:             nextSeq,
			RetrievalConfidence: retrievalConfidence,
			MemoryQuestionID:    memoryQuestionID,
		})
	}
	finishWithError := func(status, message string) {
		if err := persistParts(status, message); err != nil {
			slog.Error("保存中断回复失败", "thread_id", threadID, "message_id", assistantID, "error", err)
		}
		publish(StreamEvent{Type: "error", Error: message})
	}
	agentEvents, err := s.agentRunner.Stream(gctx, input)
	if err != nil {
		finishWithError(store.MessageStatusFailed, err.Error())
		return
	}
	publishProgress := func(evt agent.AgentEvent) {
		if evt.Type == agent.EventToolCall || evt.Type == agent.EventToolResult || (nextSeq+1)%persistEvery == 0 {
			if err := persistParts(store.MessageStatusGenerating, ""); err != nil {
				slog.Warn("保存流式回复快照失败", "thread_id", threadID, "message_id", assistantID, "error", err)
			}
		}
		publish(StreamEvent{
			Type: evt.Type, Content: evt.Content, ID: evt.ID,
			Label: evt.Label, TaskID: evt.TaskID, Error: evt.Error,
		})
	}

	// findOrInitTaskPart 按 taskID 找/建 tool_call part，返回下标（子 Agent 事件归入此卡片）。
	// ack tool_result 带 ID=tool_use_id + TaskID：映射到已有的 dispatch_subagent part（按 ID 匹配）。
	// 后续子 Agent 事件只带 TaskID（无 ID）：复用已建立的映射，没有则新建卡片。
	findOrInitTaskPart := func(taskID, toolCallID string) int {
		if idx, ok := taskParts[taskID]; ok {
			return idx
		}
		for i := range parts {
			if parts[i].Type == store.PartToolCall && parts[i].ID == taskID {
				taskParts[taskID] = i
				return i
			}
		}
		// ack 阶段：按 tool_use_id 找已有的 dispatch_subagent part。
		if toolCallID != "" {
			for i := range parts {
				if parts[i].Type == store.PartToolCall && parts[i].ID == toolCallID {
					taskParts[taskID] = i
					return i
				}
			}
		}
		// 首次见到 taskID 但无对应 part（异常）：新建承载卡片。
		appendPart(store.MessagePart{
			Type: store.PartToolCall, ID: taskID, Label: "dispatch_subagent",
			Content: "", Status: "running",
		})
		idx := len(parts) - 1
		taskParts[taskID] = idx
		return idx
	}

	for evt := range agentEvents {
		if evt.Type == agent.EventModelStep {
			if evt.TaskID == "" {
				currentStep = evt.Step
			}
			continue
		}
		if evt.Type == agent.EventRetrievalConfidence {
			if evt.TaskID == "" {
				retrievalConfidence = evt.RetrievalConfidence
			}
			continue
		}
		// 带 TaskID 的事件来自子 Agent → 归入对应 dispatch_subagent 卡片，不混入主 Agent 文本。
		if evt.TaskID != "" {
			idx := findOrInitTaskPart(evt.TaskID, evt.ID)
			if evt.ID == evt.TaskID && parts[idx].Status == "done" {
				continue
			}
			switch evt.Type {
			case agent.EventReasoning, agent.EventToken:
				parts[idx].Content += evt.Content
			case agent.EventToolCall:
				parts[idx].Content += "\n[tool_call] " + evt.Label + ": " + evt.Content
			case agent.EventToolResult:
				// ack tool_result（id=tool_use_id ≠ task_id）：追加内容，保持 running。
				// task_completion tool_result（id=task_id）：追加最终结果 + 标记 done。
				if evt.ID == evt.TaskID {
					parts[idx].Status = "done"
					parts[idx].Content += "\n--- result ---\n" + evt.Content
				} else if evt.ID != "" {
					parts[idx].ID = evt.TaskID
					parts[idx].Content += "\n" + evt.Content
				}
			}
			publishProgress(evt)
			continue
		}
		switch evt.Type {
		case agent.EventReasoning:
			// 合并到最后一个 reasoning part（若最后是 reasoning 则追加，否则新建）
			if n := len(parts); n > 0 && parts[n-1].Type == store.PartReasoning && parts[n-1].Step == currentStep {
				parts[n-1].Content += evt.Content
			} else {
				appendPart(store.MessagePart{Type: store.PartReasoning, Content: evt.Content})
			}
		case agent.EventToken:
			answer += evt.Content
			// 合并到最后一个 text part
			if n := len(parts); n > 0 && parts[n-1].Type == store.PartText && parts[n-1].Step == currentStep {
				parts[n-1].Content += evt.Content
			} else {
				appendPart(store.MessagePart{Type: store.PartText, Content: evt.Content})
			}
		case agent.EventToolCall:
			// pipeline 中间步骤（无 ID，有 Label）→ 追加到最后一个 running tool_call
			if evt.ID == "" && evt.Label != "" {
				if n := len(parts); n > 0 && parts[n-1].Type == store.PartToolCall && parts[n-1].Status == "running" {
					parts[n-1].Content += "\n" + evt.Content
				}
			} else {
				// 正常工具调用（有 ID）→ 按 ID 匹配或新建
				found := false
				if evt.ID != "" {
					for i := range parts {
						if parts[i].Type == store.PartToolCall && parts[i].ID == evt.ID && parts[i].Step == currentStep {
							parts[i].Content += evt.Content
							found = true
							break
						}
					}
				}
				if !found {
					for i := len(parts) - 1; i >= 0; i-- {
						if parts[i].Type == store.PartToolCall && parts[i].Status == "running" && parts[i].Label != "" && parts[i].Step == currentStep {
							if !strings.HasSuffix(strings.TrimRight(parts[i].Content, " \t\r\n"), "}") {
								parts[i].Content += evt.Content
								found = true
							}
							break
						}
					}
				}
				if !found {
					appendPart(store.MessagePart{
						Type: store.PartToolCall, ID: evt.ID, Label: evt.Label,
						Content: evt.Content, Status: "running",
					})
				}
			}
		case agent.EventToolResult:
			// 配对到同 ID 的 tool_call part，更新 status=done + result
			found := false
			for i := range parts {
				if parts[i].Type == store.PartToolCall && parts[i].ID == evt.ID && parts[i].Step == currentStep {
					parts[i].Status = "done"
					parts[i].Content += "\n--- result ---\n" + evt.Content
					found = true
					break
				}
			}
			if !found {
				// 无对应 tool_call（异常），单独创建
				appendPart(store.MessagePart{
					Type: store.PartToolResult, ID: evt.ID, Label: evt.Label,
					Content: evt.Content, Status: "done",
				})
			}
		case agent.EventDone:
			// 最终落库（parts + completed 状态）
			if err := persistParts(store.MessageStatusCompleted, ""); err != nil {
				slog.Error("保存对话回复失败", "thread_id", threadID, "message_id", assistantID, "error", err)
				finishWithError(store.MessageStatusFailed, "保存回复失败")
				return
			}
			now := time.Now().Format("2006-01-02 15:04:05")
			publish(StreamEvent{Type: "done", Metadata: &StreamDoneMeta{
				Answer:             answer,
				ThreadID:           threadID,
				Question:           question,
				AssistantMessageID: assistantID,
				UserMessageID:      userMsgID,
				CreatedAt:          now,
			}})
			return
		case agent.EventError:
			if gctx.Err() != nil {
				finishWithError(store.MessageStatusCancelled, "生成已停止")
			} else {
				finishWithError(store.MessageStatusFailed, evt.Error)
			}
			return
		}
		publishProgress(evt)
	}

	// 超时/取消：保留部分回答（不删除），标记 cancelled
	if gctx.Err() != nil {
		finishWithError(store.MessageStatusCancelled, "生成已停止")
		return
	}
	finishWithError(store.MessageStatusFailed, "生成已中断")
}

// ResumeStream 先订阅实时流，再读取持久化快照，避免快照读取与订阅之间丢失事件。
func (s *ChatService) ResumeStream(ctx context.Context, threadID, userID, messageID int64, since *int) ([]StreamEvent, <-chan StreamEvent, func(), error) {
	if _, err := s.authorizedThread(ctx, threadID, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
		}
		return nil, nil, nil, err
	}
	if messageID == 0 && since != nil {
		replay, ch, unsub, ok := s.gateway.Subscribe(strconv.FormatInt(threadID, 10), *since)
		if !ok {
			return nil, nil, nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "无进行中的生成"}
		}
		return replay, ch, unsub, nil
	}
	replay, ch, unsub, active := s.gateway.Subscribe(strconv.FormatInt(threadID, 10), 0)
	stop := func() {
		if unsub != nil {
			unsub()
		}
	}
	var reply *store.Message
	var err error
	if messageID == 0 {
		reply, err = s.store.LatestReply(ctx, threadID)
	} else {
		reply, err = s.store.GetMessage(ctx, messageID, threadID)
	}
	if err != nil || reply.Role != "assistant" {
		stop()
		if err == nil || errors.Is(err, gorm.ErrRecordNotFound) {
			err = errcode.AppError{Code: errcode.ErrNotFound, Message: "回复不存在"}
		}
		return nil, nil, nil, err
	}
	result := []StreamEvent{{Type: "snapshot", Seq: reply.LastSeq, MessageID: reply.ID, Snapshot: reply}}
	if !active || reply.Status != store.MessageStatusGenerating {
		stop()
		return result, nil, nil, nil
	}
	for _, evt := range replay {
		if evt.MessageID == reply.ID && evt.Seq > reply.LastSeq {
			result = append(result, evt)
		}
	}
	return result, ch, unsub, nil
}

// CancelGeneration 取消生成。
func (s *ChatService) CancelGeneration(ctx context.Context, threadID, userID int64) error {
	if _, err := s.authorizedThread(ctx, threadID, userID); err != nil {
		return errcode.AppError{Code: errcode.ErrNotFound, Message: "会话不存在"}
	}
	if !s.gateway.Cancel(strconv.FormatInt(threadID, 10)) {
		return errcode.AppError{Code: errcode.ErrParam, Message: "无进行中的生成"}
	}
	return nil
}

// truncateRunes 截断字符串到指定 rune 数。
func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func WithLibraryAccess(check func(context.Context, int64) error) ChatServiceOption {
	return func(s *ChatService) { s.checkLibrary = check }
}
func (s *ChatService) authorizeLibrary(ctx context.Context, userID, id int64) error {
	if id == 0 {
		return nil
	}
	if s.checkLibrary == nil || id < 0 || s.checkLibrary(identity.WithUserID(ctx, userID), id) != nil {
		return errcode.AppError{Code: errcode.ErrNotFound, Message: "知识库不可用"}
	}
	return nil
}
func (s *ChatService) authorizedThread(ctx context.Context, id, user int64) (*store.Thread, error) {
	thread, err := s.store.GetThread(ctx, id, user)
	if err != nil {
		return nil, err
	}
	if s.authorizeLibrary(ctx, user, thread.LibraryID) != nil {
		return nil, gorm.ErrRecordNotFound
	}
	return thread, nil
}
