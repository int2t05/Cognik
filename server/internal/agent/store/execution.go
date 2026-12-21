// Package store 保存回复恢复所需的模型步骤。
package store

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

// SaveTurnBudget 在调用开始前保存本轮余额，只允许生成中的回复继续消费额度。
func (s *SQLiteStore) SaveTurnBudget(ctx context.Context, budget TurnBudget) error {
	result := s.db.WithContext(ctx).Exec(
		"INSERT INTO turn_budgets (reply_id, tokens_left, tools_left, charged_tools) "+
			"SELECT id, ?, ?, ? FROM messages WHERE id = ? AND role = 'assistant' AND status = ? "+
			"ON CONFLICT (reply_id) DO UPDATE SET tokens_left = excluded.tokens_left, "+
			"tools_left = excluded.tools_left, charged_tools = excluded.charged_tools "+
			"WHERE excluded.tokens_left <= turn_budgets.tokens_left AND excluded.tools_left <= turn_budgets.tools_left",
		budget.TokensLeft, budget.ToolsLeft, budget.ChargedTools, budget.ReplyID, MessageStatusGenerating,
	)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// GetTurnBudget 返回最新余额。旧回复可从模型断点中的预算继续。
func (s *SQLiteStore) GetTurnBudget(ctx context.Context, replyID int64) (*TurnBudget, error) {
	var budget TurnBudget
	err := s.db.WithContext(ctx).Take(&budget, replyID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &budget, err
}

// SaveModelStep 在工具执行前持久化完整模型决策与当时的上下文。
func (s *SQLiteStore) SaveModelStep(ctx context.Context, step ModelStep) error {
	result := s.db.WithContext(ctx).Exec(
		"INSERT INTO model_steps (reply_id, invocation_id, step, input, message, pending_tasks, can_resume, tokens_left, tools_left) "+
			"SELECT id, ?, ?, ?, ?, ?, ?, ?, ? FROM messages WHERE id = ? AND role = 'assistant' AND status = ? "+
			"ON CONFLICT (reply_id, invocation_id) DO UPDATE SET step = excluded.step, input = excluded.input, message = excluded.message, "+
			"pending_tasks = excluded.pending_tasks, can_resume = excluded.can_resume, tokens_left = excluded.tokens_left, tools_left = excluded.tools_left "+
			"WHERE excluded.step > model_steps.step",
		step.InvocationID, step.Step, step.Input, step.Message, step.PendingTasks, step.CanResume, step.TokensLeft, step.ToolsLeft, step.ReplyID, MessageStatusGenerating,
	)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// GetModelStep 返回指定子循环最近的模型断点。
func (s *SQLiteStore) GetModelStep(ctx context.Context, replyID int64, invocationID string) (*ModelStep, error) {
	var step ModelStep
	err := s.db.WithContext(ctx).Where("reply_id = ? AND invocation_id = ?", replyID, invocationID).Take(&step).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &step, err
}

// SaveTaskDispatch 在子循环启动前绑定任务身份和输入。
func (s *SQLiteStore) SaveTaskDispatch(ctx context.Context, task TaskDispatch) error {
	result := s.db.WithContext(ctx).Exec(
		"INSERT INTO task_dispatches (reply_id, invocation_id, task_id, tool_call_id, arguments) "+
			"SELECT m.id, ?, ?, ?, ? FROM messages m JOIN tool_call_traces t ON t.reply_id = m.id "+
			"WHERE m.id = ? AND m.status = ? AND t.invocation_id = ? AND t.status = 'running'",
		task.InvocationID, task.TaskID, task.ToolCallID, task.Arguments, task.ReplyID, MessageStatusGenerating, task.InvocationID,
	)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// SaveTaskOutcome 在原回复仍可生成时保存已派发任务的结果。
func (s *SQLiteStore) SaveTaskOutcome(ctx context.Context, task TaskOutcome) error {
	result := s.db.WithContext(ctx).Exec(
		"INSERT INTO task_outcomes (reply_id, invocation_id, task_id, status, result) "+
			"SELECT m.id, ?, ?, ?, ? FROM messages m JOIN tool_call_traces t ON t.reply_id = m.id "+
			"JOIN task_dispatches d ON d.reply_id = t.reply_id AND d.invocation_id = t.invocation_id "+
			"WHERE m.id = ? AND m.status = ? AND t.invocation_id = ? AND d.task_id = ? AND t.status IN ('running', 'interrupted')",
		task.InvocationID, task.TaskID, task.Status, task.Result, task.ReplyID, MessageStatusGenerating, task.InvocationID, task.TaskID,
	)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// InterruptedTurn 将恢复输入和该轮次的归属一起加载。
type InterruptedTurn struct {
	ModelStep  `gorm:"embedded"`
	MessageID  int64
	ThreadID   int64
	UserID     int64
	QuestionID int64
}

// ListInterruptedTurns 只读取各会话最近的回复，旧轮次不会覆盖最新回复的事件流。
func (s *SQLiteStore) ListInterruptedTurns(ctx context.Context) ([]InterruptedTurn, error) {
	var turns []InterruptedTurn
	err := s.db.WithContext(ctx).Raw(
		"SELECT s.*, m.id AS message_id, m.thread_id, t.user_id, "+
			"(SELECT MAX(q.id) FROM messages q WHERE q.thread_id = m.thread_id AND q.role = 'user' AND q.id < m.id) AS question_id "+
			"FROM model_steps s JOIN messages m ON m.id = s.reply_id JOIN threads t ON t.id = m.thread_id "+
			"WHERE s.invocation_id = '' AND s.can_resume AND m.status = ? AND m.turn_id <> '' "+
			"AND NOT EXISTS (SELECT 1 FROM messages later WHERE later.thread_id = m.thread_id AND later.role = 'assistant' AND later.id > m.id) "+
			"ORDER BY m.id", MessageStatusGenerating,
	).Scan(&turns).Error
	return turns, err
}

// ReplayCall 区分未开始、已返回结果和结果仍待核实的调用。
type ReplayCall struct {
	ID                 int64
	InvocationID       string
	ParentInvocationID string
	Tool               string
	Status             string
	Result             *string
	TaskID             string
	TaskStatus         string
	TaskResult         string
	ToolCallID         string
	Arguments          *string
}

// ListReplayCalls 在同一查询中加载本轮各 Agent 的调用与结果。
func (s *SQLiteStore) ListReplayCalls(ctx context.Context, replyID int64) ([]ReplayCall, error) {
	var calls []ReplayCall
	err := s.db.WithContext(ctx).Raw(
		"SELECT t.id, t.invocation_id, t.parent_invocation_id, t.tool, t.status, o.result, COALESCE(d.task_id, a.task_id) AS task_id, "+
			"a.status AS task_status, a.result AS task_result, d.tool_call_id, d.arguments "+
			"FROM tool_call_traces t LEFT JOIN tool_outcomes o ON o.trace_id = t.id "+
			"LEFT JOIN task_outcomes a ON a.reply_id = t.reply_id AND a.invocation_id = t.invocation_id "+
			"LEFT JOIN task_dispatches d ON d.reply_id = t.reply_id AND d.invocation_id = t.invocation_id "+
			"WHERE t.reply_id = ? ORDER BY t.id", replyID,
	).Scan(&calls).Error
	return calls, err
}
