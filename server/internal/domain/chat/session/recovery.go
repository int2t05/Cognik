// Package session 负责服务重启后的 Agent 回复恢复。
package session

import (
	"cognik/internal/shared/pkg/identity"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/store"
)

type interruptedReply struct {
	libraryID int64
	reply     *store.Message
	question  *store.Message
	userID    int64
	replay    *agent.ExecutionResume
}

// CleanupStale 恢复已有安全断点的回复，其余保留快照并标记中断。
func (s *ChatService) CleanupStale(ctx context.Context) error {
	if s.agentRunner == nil || s.gateway == nil {
		_, err := s.store.CleanupStale(ctx)
		return err
	}
	turns, err := s.store.ListInterruptedTurns(ctx)
	if err != nil {
		return err
	}
	var resumable []*interruptedReply
	var keepIDs []int64
	for _, turn := range turns {
		replay, err := s.loadInterruptedReply(ctx, turn)
		if err != nil {
			slog.Warn("加载恢复断点失败", "reply_id", turn.MessageID, "error", err)
			continue
		}
		if replay != nil {
			resumable = append(resumable, replay)
			keepIDs = append(keepIDs, turn.MessageID)
		}
	}
	if _, err := s.store.CleanupStale(ctx, keepIDs...); err != nil {
		return err
	}
	for _, replay := range resumable {
		if err := s.resumeInterruptedReply(ctx, replay); err != nil {
			slog.Warn("恢复中断回复失败", "reply_id", replay.reply.ID, "error", err)
			replay.reply.Status = store.MessageStatusFailed
			replay.reply.Error = "服务重启，无法恢复生成"
			if err := s.store.UpdateMessage(ctx, replay.reply); err != nil {
				return err
			}
		}
	}
	return nil
}

// loadInterruptedReply 加载已完成的模型决策，保留当前步骤前的回复部件。
func (s *ChatService) loadInterruptedReply(ctx context.Context, turn store.InterruptedTurn) (*interruptedReply, error) {
	reply, err := s.store.GetMessage(ctx, turn.MessageID, turn.ThreadID)
	if err != nil {
		return nil, err
	}
	if time.Now().After(reply.CreatedAt.Add(generationTimeout)) {
		return nil, nil
	}
	if s.checkResumeAccess != nil {
		if err := s.checkResumeAccess(ctx, turn.UserID, reply.AuthSessionID); err != nil {
			return nil, err
		}
	}
	thread, err := s.authorizedThread(ctx, turn.ThreadID, turn.UserID)
	if err != nil {
		return nil, err
	}
	question, err := s.store.GetMessage(ctx, turn.QuestionID, turn.ThreadID)
	if err != nil {
		return nil, err
	}
	calls, err := s.store.ListReplayCalls(ctx, turn.MessageID)
	if err != nil {
		return nil, err
	}
	scopedCalls := make(map[string][]store.ReplayCall)
	for _, call := range calls {
		scopedCalls[call.ParentInvocationID] = append(scopedCalls[call.ParentInvocationID], call)
	}
	turnCtx := agent.WithTurnID(agent.WithSessionID(agent.WithUserID(identity.WithLibrary(ctx, thread.LibraryID), turn.UserID), strconv.FormatInt(turn.ThreadID, 10)), reply.TurnID)
	replay, err := s.loadExecutionResume(turnCtx, turn.ModelStep, scopedCalls)
	if err != nil || replay == nil {
		return nil, err
	}
	budget, err := s.store.GetTurnBudget(ctx, turn.MessageID)
	if err != nil {
		return nil, err
	}
	if budget != nil {
		replay.Budget = &agent.BudgetState{TokensLeft: budget.TokensLeft, ToolsLeft: budget.ToolsLeft}
		if err := json.Unmarshal([]byte(budget.ChargedTools), &replay.Budget.ChargedTools); err != nil {
			return nil, err
		}
	} else if turn.TokensLeft >= 0 && turn.ToolsLeft >= 0 {
		replay.Budget = &agent.BudgetState{TokensLeft: turn.TokensLeft, ToolsLeft: turn.ToolsLeft}
	}
	parts, err := store.ParseParts(reply.Parts)
	if err != nil {
		return nil, err
	}
	parts = slices.DeleteFunc(parts, func(part store.MessagePart) bool { return part.Step >= turn.Step })
	for _, task := range replay.Pending {
		if task.Status != "" {
			continue
		}
		// 子循环从持久化决策续跑，清除旧卡片内未提交的流式预览。
		for i := range parts {
			if parts[i].Type == store.PartToolCall && parts[i].ID == task.ID {
				parts[i].Content = task.Arguments
				parts[i].Status = "running"
			}
		}
	}
	reply.Parts, err = store.PartsToJSON(parts)
	if err != nil {
		return nil, err
	}
	return &interruptedReply{libraryID: thread.LibraryID, reply: reply, question: question, userID: turn.UserID, replay: replay}, nil
}

// loadExecutionResume 为每个循环恢复自己的模型上下文和工具调用。
func (s *ChatService) loadExecutionResume(ctx context.Context, step store.ModelStep, scopedCalls map[string][]store.ReplayCall) (*agent.ExecutionResume, error) {
	replay := &agent.ExecutionResume{Step: agent.ModelStep{Number: step.Step},
		Calls: make(map[string]string), Tasks: make(map[string]agent.RecoveredTask), ReadRetries: make(map[string]agent.ReadRetry)}
	if err := json.Unmarshal([]byte(step.Input), &replay.Step.Input); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(step.Message), &replay.Step.Output); err != nil {
		return nil, err
	}
	if step.PendingTasks != "" {
		if err := json.Unmarshal([]byte(step.PendingTasks), &replay.Step.Pending); err != nil {
			return nil, err
		}
	}
	if replay.Step.Output == nil || replay.Step.Output.Role != llm.Assistant || len(replay.Step.Input) == 0 || step.Step < 0 {
		return nil, fmt.Errorf("保存的模型步骤不完整")
	}
	calls := scopedCalls[step.InvocationID]
	invocations := make(map[string]int, len(replay.Step.Output.ToolCalls))
	for i := range replay.Step.Output.ToolCalls {
		invocations[agent.ToolInvocationID(agent.WithToolInvocation(ctx, step.Step, i))] = i
	}
	byInvocation := make(map[string]store.ReplayCall, len(calls))
	for _, call := range calls {
		byInvocation[call.InvocationID] = call
	}
	for _, pending := range replay.Step.Pending {
		task, err := s.recoverTask(ctx, step.ReplyID, pending, byInvocation[pending.InvocationID], scopedCalls)
		if err != nil || task == nil {
			return nil, err
		}
		replay.Pending = append(replay.Pending, *task)
	}
	for _, call := range calls {
		i, ok := invocations[call.InvocationID]
		if !ok {
			continue
		}
		if call.Tool == "dispatch_subagent" {
			// 派发失败只有普通工具结果，不会产生子任务。
			if call.TaskID == "" && call.Result != nil && strings.HasPrefix(*call.Result, "派发失败: ") {
				replay.Calls[call.InvocationID] = *call.Result
				continue
			}
			task, err := s.recoverTask(ctx, step.ReplyID, agent.PendingTask{
				ID: call.TaskID, InvocationID: call.InvocationID, ToolCallID: replay.Step.Output.ToolCalls[i].ID,
			}, call, scopedCalls)
			if err != nil || task == nil {
				return nil, err
			}
			replay.Tasks[call.InvocationID] = *task
			continue
		}
		if call.Result != nil {
			replay.Calls[call.InvocationID] = *call.Result
			continue
		}
		toolCall := replay.Step.Output.ToolCalls[i]
		if toolCall.Function.Name != call.Tool {
			return nil, nil
		}
		if (call.Status == "running" || call.Status == "interrupted") && s.agentRunner.CanRetryToolRead(toolCall) {
			replay.ReadRetries[call.InvocationID] = s.retryRead(step.ReplyID, call.ID)
			continue
		}
		// 以原身份、调用标识和参数查证，避免重做可能已经提交的写入。
		callCtx := agent.WithToolInvocation(ctx, step.Step, i)
		result, confirmed, err := s.agentRunner.ReadCommittedToolResult(callCtx, toolCall)
		if err != nil || !confirmed {
			return nil, err
		}
		if err := s.store.ConfirmToolCall(ctx, call.ID, result); err != nil {
			return nil, err
		}
		replay.Calls[call.InvocationID] = result
	}
	return replay, nil
}

// retryRead 在实际发起重试时重开审计，恢复阶段只检查可重试性。
func (s *ChatService) retryRead(replyID, callID int64) agent.ReadRetry {
	return func(ctx context.Context) (func(agent.ToolCompletion) error, error) {
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := s.store.ResumeToolRead(writeCtx, replyID, callID); err != nil {
			return nil, err
		}
		return s.finishToolCall(ctx, callID), nil
	}
}

// recoverTask 复用任务终态，或递归加载未完成子循环的断点。
func (s *ChatService) recoverTask(ctx context.Context, replyID int64, pending agent.PendingTask, call store.ReplayCall, scopedCalls map[string][]store.ReplayCall) (*agent.RecoveredTask, error) {
	if call.Tool != "dispatch_subagent" || pending.ID == "" || pending.ID != call.TaskID || pending.ToolCallID == "" ||
		(call.ToolCallID != "" && pending.ToolCallID != call.ToolCallID) {
		return nil, nil
	}
	recovered := &agent.RecoveredTask{PendingTask: pending, Status: call.TaskStatus, Result: call.TaskResult}
	if call.TaskStatus == "" {
		if call.Arguments == nil || call.Result != nil {
			return nil, nil
		}
		recovered.Arguments = *call.Arguments
		step, err := s.store.GetModelStep(ctx, replyID, pending.InvocationID)
		if err != nil {
			return nil, err
		}
		if step != nil {
			resume, err := s.loadExecutionResume(agent.WithRestoredInvocation(ctx, pending.InvocationID), *step, scopedCalls)
			if err != nil || resume == nil {
				return nil, err
			}
			recovered.Resume = resume
		}
	} else if call.TaskStatus != agent.TaskDone && call.TaskStatus != agent.TaskFailed {
		return nil, nil
	}
	if call.Result == nil {
		recovered.Finish = func(completion agent.ToolCompletion) error {
			if completion.Result == nil {
				return nil
			}
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			return s.store.FinishRecoveredTask(writeCtx, call.ID, string(completion.Status), completion.Result)
		}
	}
	return recovered, nil
}

func (s *ChatService) resumeInterruptedReply(ctx context.Context, turn *interruptedReply) error {
	question, err := store.MessageText(turn.question.Parts)
	if err != nil {
		return err
	}
	runID := strconv.FormatInt(turn.reply.ThreadID, 10)
	turnIdentity := agent.WithTurnID(agent.WithSessionID(agent.WithUserID(identity.WithLibrary(context.Background(), turn.libraryID), turn.userID), runID), turn.reply.TurnID)
	gctx, cancel := context.WithDeadline(agent.WithLibraryCheck(turnIdentity, s.checkLibrary), turn.reply.CreatedAt.Add(generationTimeout))
	if err := s.gateway.StartAt(runID, cancel, turn.reply.LastSeq+1); err != nil {
		cancel()
		return err
	}
	// 先更新快照。重连只追加续跑产生的新事件，序号保持递增。
	if err := s.store.UpdateMessage(ctx, turn.reply); err != nil {
		cancel()
		s.gateway.Finish(runID)
		return err
	}
	if turn.question.LocalOnly {
		gctx = agent.WithLocalKnowledge(gctx)
	}
	gctx = s.withExecutionRecording(agent.WithExecutionResume(gctx, turn.replay), turn.reply.ThreadID, turn.reply.ID)
	go func() {
		defer cancel()
		s.runAgent(gctx, runID, turn.reply.ThreadID, turn.question.ID, turn.reply, question, turn.replay.Step.Input)
	}()
	return nil
}
