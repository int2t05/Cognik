// Package session 调度已完成问答的后台记忆提取。
package session

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/store"

	"gorm.io/gorm"
)

// WithTurnMemory 配置后台提取。提取器只收到当轮问答和已验证的账户作用域。
func WithTurnMemory(extract func(context.Context, string, int64, string, string) error) ChatServiceOption {
	return func(s *ChatService) { s.extractTurnMemory = extract }
}

// RunMemoryJobs 串行处理后台任务。任务租约覆盖模型和文件写入截止时间。
func (s *ChatService) RunMemoryJobs(ctx context.Context, pollInterval time.Duration) {
	if s.extractTurnMemory == nil {
		return
	}
	const jobTimeout = time.Minute
	const lease = jobTimeout + 15*time.Second
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		job, err := s.store.ClaimMemoryJob(ctx, time.Now().UTC(), lease)
		if err != nil && ctx.Err() == nil {
			slog.Warn("领取记忆提取任务失败", "error", err)
		}
		if job == nil {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				continue
			}
		}
		workCtx, cancel := context.WithTimeout(ctx, jobTimeout)
		err = s.extractMemoryJob(workCtx, job)
		cancel()
		if ctx.Err() != nil {
			return
		}
		var retryAt *time.Time
		if err != nil {
			delay := 5 * time.Second << (job.Attempts - 1)
			next := time.Now().UTC().Add(delay)
			retryAt = &next
			slog.Warn("记忆提取任务失败", "reply_id", job.ReplyID, "attempt", job.Attempts, "error", err)
		}
		if err := s.store.FinishMemoryJob(ctx, job, retryAt); err != nil && ctx.Err() == nil {
			slog.Warn("保存记忆任务处理结果失败", "reply_id", job.ReplyID, "error", err)
		}
	}
}

// extractMemoryJob 读取持久化的当轮文本，排除推理和工具内容。
func (s *ChatService) extractMemoryJob(ctx context.Context, job *store.MemoryJob) error {
	userID, err := s.store.ThreadOwner(ctx, job.ThreadID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	question, err := s.store.GetMessage(ctx, job.QuestionID, job.ThreadID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	reply, err := s.store.GetMessage(ctx, job.ReplyID, job.ThreadID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if userID <= 0 || question.Role != "user" || reply.Role != "assistant" || reply.Status != store.MessageStatusCompleted {
		return nil
	}
	q, err := store.MessageText(question.Parts)
	if err != nil {
		return err
	}
	a, err := store.MessageText(reply.Parts)
	if err != nil {
		return err
	}
	sessionID := strconv.FormatInt(job.ThreadID, 10)
	identity := agent.WithSessionID(agent.WithUserID(ctx, userID), sessionID)
	return s.extractTurnMemory(identity, sessionID, job.ReplyID, q, a)
}
