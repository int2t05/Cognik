// Package store 持久化轮次内的工具执行记录。
package store

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// BeginToolCall 仅给仍在生成的回复登记调用，避免会话删除后出现孤立记录。
func (s *SQLiteStore) BeginToolCall(ctx context.Context, trace ToolCallTrace) (int64, error) {
	var id int64
	result := s.db.WithContext(ctx).Raw(
		"INSERT INTO tool_call_traces (thread_id, reply_id, tool, invocation_id, parent_invocation_id, status, started_at) "+
			"SELECT thread_id, id, ?, ?, ?, 'running', ? FROM messages WHERE id = ? AND thread_id = ? AND status = ? RETURNING id",
		trace.Tool, trace.InvocationID, trace.ParentInvocationID, time.Now().UTC(),
		trace.ReplyID, trace.ThreadID, MessageStatusGenerating,
	).Scan(&id)
	if result.Error == nil && id == 0 {
		return 0, gorm.ErrRecordNotFound
	}
	return id, result.Error
}

// ResumeToolRead 重开原审计记录，保留调用标识和首次开始的时间。
func (s *SQLiteStore) ResumeToolRead(ctx context.Context, replyID, id int64) error {
	result := s.db.WithContext(ctx).Model(&ToolCallTrace{}).
		Where("id = ? AND reply_id = ? AND status = ?", id, replyID, "interrupted").
		Where("EXISTS (SELECT 1 FROM messages WHERE id = ? AND status = ?)", replyID, MessageStatusGenerating).
		Where("NOT EXISTS (SELECT 1 FROM tool_outcomes WHERE trace_id = ?)", id).
		Updates(map[string]any{"status": "running", "finished_at": nil})
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// FinishToolCall 同时保存终态和实际工具输出。只有仍在生成的回复保留恢复用输出。
func (s *SQLiteStore) FinishToolCall(ctx context.Context, id int64, status string, outcome *string) error {
	return s.finishToolCall(ctx, id, []string{"running"}, status, outcome)
}

// ConfirmToolCall 补记已通过业务凭证核实的调用结果。
func (s *SQLiteStore) ConfirmToolCall(ctx context.Context, id int64, outcome string) error {
	return s.FinishRecoveredTask(ctx, id, "succeeded", &outcome)
}

// FinishRecoveredTask 为原有调用补记恢复后送达的完成通知。
func (s *SQLiteStore) FinishRecoveredTask(ctx context.Context, id int64, status string, outcome *string) error {
	return s.finishToolCall(ctx, id, []string{"running", "interrupted"}, status, outcome)
}

func (s *SQLiteStore) finishToolCall(ctx context.Context, id int64, previous []string, status string, outcome *string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&ToolCallTrace{}).Where("id = ? AND status IN ?", id, previous).
			Updates(map[string]any{"status": status, "finished_at": time.Now().UTC()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if outcome == nil {
			return nil
		}
		return tx.Exec(
			"INSERT INTO tool_outcomes (trace_id, reply_id, result) "+
				"SELECT t.id, t.reply_id, ? FROM tool_call_traces t JOIN messages m ON m.id = t.reply_id WHERE t.id = ? AND m.status = ?",
			*outcome, id, MessageStatusGenerating,
		).Error
	})
}

// ListToolCalls 按记录 ID 正向分页，新调用不会改变已返回页的顺序。
func (s *SQLiteStore) ListToolCalls(ctx context.Context, threadID, afterID int64, limit int) ([]ToolCallTrace, error) {
	items := make([]ToolCallTrace, 0, limit)
	err := s.db.WithContext(ctx).Where("thread_id = ? AND id > ?", threadID, afterID).
		Order("id ASC").Limit(limit).Find(&items).Error
	return items, err
}

// ThreadUsage 仅聚合计数字段，查看轨迹时无需加载对话和工具正文。
func (s *SQLiteStore) ThreadUsage(ctx context.Context, threadID int64) (ModelUsage, error) {
	var usage ModelUsage
	err := s.db.WithContext(ctx).Model(&Message{}).Where("thread_id = ?", threadID).Select(`
 COALESCE(SUM(model_calls),0) AS model_calls,
 COALESCE(SUM(reported_calls),0) AS reported_calls,
 COALESCE(SUM(input_tokens),0) AS input_tokens,
 COALESCE(SUM(output_tokens),0) AS output_tokens,
 COALESCE(SUM(cache_reported_calls),0) AS cache_reported_calls,
 COALESCE(SUM(cached_input_tokens),0) AS cached_input_tokens,
 COALESCE(SUM(uncached_input_tokens),0) AS uncached_input_tokens`).Scan(&usage).Error
	return usage, err
}
