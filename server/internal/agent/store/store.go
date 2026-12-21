// Package store 提供 Agent 对话数据的独立存储（SQLite）。
// store.go：ChatStore 接口 + SQLite 实现。

package store

import (
	"cognik/internal/shared/pkg/identity"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"cognik/internal/shared/pkg/textutil"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ChatStore Agent 对话数据存储接口（与业务 PostgreSQL 隔离）。
type ChatStore interface {
	ListThreads(ctx context.Context, userID int64) ([]Thread, error)
	CreateThread(ctx context.Context, userID int64, title string) (*Thread, error)
	GetThread(ctx context.Context, threadID, userID int64) (*Thread, error)
	DeleteThread(ctx context.Context, threadID, userID int64) error
	UpdateThread(ctx context.Context, thread *Thread) error
	SaveTurn(ctx context.Context, threadID, userID int64, firstTitle string, historyLimit int, question, reply *Message) ([]Message, error)

	SaveMessage(ctx context.Context, msg *Message) error
	ListMessages(ctx context.Context, threadID int64) ([]Message, error)
	UpdateMessage(ctx context.Context, msg *Message) error
	AddModelUsage(ctx context.Context, replyID int64, usage ModelUsage) error
	ClaimMemoryJob(ctx context.Context, now time.Time, lease time.Duration) (*MemoryJob, error)
	FinishMemoryJob(ctx context.Context, job *MemoryJob, retryAt *time.Time) error
	ThreadOwner(ctx context.Context, threadID int64) (int64, error)
	SetFeedback(ctx context.Context, threadID, messageID, userID int64, feedback int16) error
	GetMessage(ctx context.Context, messageID, threadID int64) (*Message, error)
	LatestReply(ctx context.Context, threadID int64) (*Message, error)
	CleanupStale(ctx context.Context, keepReplies ...int64) (int64, error)
	BeginToolCall(ctx context.Context, trace ToolCallTrace) (int64, error)
	ResumeToolRead(ctx context.Context, replyID, id int64) error
	FinishToolCall(ctx context.Context, id int64, status string, outcome *string) error
	ConfirmToolCall(ctx context.Context, id int64, outcome string) error
	FinishRecoveredTask(ctx context.Context, id int64, status string, outcome *string) error
	SaveModelStep(ctx context.Context, step ModelStep) error
	SaveTaskOutcome(ctx context.Context, task TaskOutcome) error
	SaveTaskDispatch(ctx context.Context, task TaskDispatch) error
	GetModelStep(ctx context.Context, replyID int64, invocationID string) (*ModelStep, error)
	SaveTurnBudget(ctx context.Context, budget TurnBudget) error
	GetTurnBudget(ctx context.Context, replyID int64) (*TurnBudget, error)
	ListInterruptedTurns(ctx context.Context) ([]InterruptedTurn, error)
	ListReplayCalls(ctx context.Context, replyID int64) ([]ReplayCall, error)
	ThreadUsage(ctx context.Context, threadID int64) (ModelUsage, error)
	ListToolCalls(ctx context.Context, threadID, afterID int64, limit int) ([]ToolCallTrace, error)
}

// SQLiteStore SQLite 实现。DB 文件 data/agent.db。
type SQLiteStore struct {
	db *gorm.DB
}

// DailyQuestionCount 是按 UTC 日期归档的用户提问数。
type DailyQuestionCount struct {
	Date  string
	Count int64
}

// CountQuestions 汇总当前存储中的提问，保存回复或恢复连接不会额外计数。
func (s *SQLiteStore) CountQuestions(ctx context.Context, startDate, endDate string, weekly bool) ([]DailyQuestionCount, error) {
	bucket := "date(created_at)"
	if weekly {
		bucket = "date(created_at, 'weekday 0', '-6 days')"
	}
	var counts []DailyQuestionCount
	err := s.db.WithContext(ctx).Model(&Message{}).
		Select(bucket+" AS date, count(*) AS count").
		Where("role = ? AND date(created_at) BETWEEN ? AND ?", "user", startDate, endDate).
		Group(bucket).Order("date").Scan(&counts).Error
	return counts, err
}

// NewSQLiteStore 创建 SQLite 存储。dbPath 为 SQLite 文件路径；用 ":memory:" 则纯内存。
// 注意：:memory: 模式下 GORM 连接池的每个连接看到独立空库，需用 shared cache 模式。
func NewSQLiteStore(dbPath string) (*SQLiteStore, error) {
	dsn := dbPath
	if dbPath == ":memory:" {
		dsn = "file::memory:?cache=shared" // 共享缓存，所有连接看到同一内存库
	} else if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		// 确保父目录存在——SQLite 驱动只创建文件，不创建目录
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("创建 SQLite 目录失败 %s: %w", dir, err)
		}
	}
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("打开 SQLite 失败: %w", err)
	}
	pool, err := db.DB()
	if err != nil {
		return nil, err
	}
	// 在单进程 SQLite 中排队读写，避免并行工具短事务争用写锁。
	pool.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&Thread{}, &Message{}, &ToolCallTrace{}, &ToolOutcome{}, &TaskOutcome{}, &TaskDispatch{}, &ModelStep{}, &TurnBudget{}, &MemoryJob{}); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("SQLite 迁移失败: %w", err)
	}
	return &SQLiteStore{db: db}, nil
}

// Close 关闭底层 DB 连接。
func (s *SQLiteStore) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// ListThreads 列出用户的对话线程（按更新时间倒序）。
func (s *SQLiteStore) ListThreads(ctx context.Context, userID int64) ([]Thread, error) {
	var threads []Thread
	if err := s.db.WithContext(ctx).Where("user_id = ?", userID).Order("updated_at DESC").Find(&threads).Error; err != nil {
		return nil, err
	}
	return threads, nil
}

func (s *SQLiteStore) CreateThread(ctx context.Context, userID int64, title string) (*Thread, error) {
	if title == "" {
		title = "新对话"
	}
	now := time.Now()
	library, _ := identity.Library(ctx)
	thread := &Thread{
		LibraryID: library,
		UserID:    userID,
		Title:     title,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.db.WithContext(ctx).Create(thread).Error; err != nil {
		return nil, err
	}
	return thread, nil
}

// DB 返回底层 *gorm.DB（供 task store 等同库模块复用）。
func (s *SQLiteStore) DB() *gorm.DB {
	return s.db
}

// GetThread 获取线程（含归属校验）。
func (s *SQLiteStore) GetThread(ctx context.Context, threadID, userID int64) (*Thread, error) {
	var thread Thread
	if err := s.db.WithContext(ctx).Where("id = ? AND user_id = ?", threadID, userID).First(&thread).Error; err != nil {
		return nil, err
	}
	return &thread, nil
}

// DeleteThread 删除线程及其全部消息。
func (s *SQLiteStore) DeleteThread(ctx context.Context, threadID, userID int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		deleted := tx.Where("id = ? AND user_id = ?", threadID, userID).Delete(&Thread{})
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		replies := tx.Model(&Message{}).Select("id").Where("thread_id = ?", threadID)
		if err := deleteExecutionHistory(tx, replies); err != nil {
			return err
		}
		if err := tx.Where("thread_id = ?", threadID).Delete(&MemoryJob{}).Error; err != nil {
			return err
		}
		if err := tx.Where("thread_id = ?", threadID).Delete(&ToolCallTrace{}).Error; err != nil {
			return err
		}
		return tx.Where("thread_id = ?", threadID).Delete(&Message{}).Error
	})
}

// SaveTurn 核对归属，在同一事务读取最近的历史并写入本轮问答。
func (s *SQLiteStore) SaveTurn(ctx context.Context, threadID, userID int64, firstTitle string, historyLimit int, question, reply *Message) ([]Message, error) {
	var history []Message
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updated := tx.Model(&Thread{}).Where("id = ? AND user_id = ?", threadID, userID).
			Updates(map[string]any{
				"title":      gorm.Expr("CASE WHEN title = ? THEN ? ELSE title END", "新对话", firstTitle),
				"updated_at": time.Now(),
			})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		// 从最新消息向前读取固定窗口，本轮问题由调用方追加。
		if err := tx.Select("role", "parts", "local_only").Where("thread_id = ? AND role IN ?", threadID, []string{"user", "assistant"}).
			Order("created_at DESC, id DESC").Limit(historyLimit).Find(&history).Error; err != nil {
			return err
		}
		// 在同一事务内确定检索范围，不依赖发送给模型的历史窗口大小。
		if question.Parts == "" {
			question.Parts = "[]"
		}
		query, err := MessageText(question.Parts)
		if err != nil {
			return err
		}
		question.LocalOnly = textutil.LocalKnowledgeOnly(query)
		if !question.LocalOnly && textutil.IsFollowUp(query) {
			// 历史已按时间倒序排列，窗口未覆盖上一问时才补查。
			var previous Message
			if i := slices.IndexFunc(history, func(m Message) bool { return m.Role == "user" }); i >= 0 {
				previous = history[i]
			} else if err := tx.Select("role", "local_only", "parts").Where("thread_id = ? AND role = ?", threadID, "user").
				Order("created_at DESC, id DESC").Limit(1).Find(&previous).Error; err != nil {
				return err
			}
			if previous.LocalOnly {
				question.LocalOnly = true
			} else if previous.Role != "" {
				// 旧消息没有保存范围，按当前规则复查其原文。
				last, err := MessageText(previous.Parts)
				question.LocalOnly = err != nil || textutil.LocalKnowledgeOnly(last)
			}
		}
		question.ThreadID, reply.ThreadID = threadID, threadID
		return tx.Create([]*Message{question, reply}).Error
	})
	if err != nil {
		return nil, err
	}
	slices.Reverse(history)
	return history, nil
}

// MessageText 提取历史上下文、检索范围和记忆任务共用的可见文本。
func MessageText(raw string) (string, error) {
	parts, err := ParseParts(raw)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	for _, part := range parts {
		if part.Type == PartText {
			text.WriteString(part.Content)
		}
	}
	return text.String(), nil
}

// UpdateThread 更新线程（标题/时间）。
func (s *SQLiteStore) UpdateThread(ctx context.Context, thread *Thread) error {
	thread.UpdatedAt = time.Now()
	return s.db.WithContext(ctx).Model(&Thread{}).Where("id = ?", thread.ID).Updates(map[string]any{
		"title":      thread.Title,
		"updated_at": thread.UpdatedAt,
	}).Error
}

// SaveMessage 保存消息（新增或更新）。
func (s *SQLiteStore) SaveMessage(ctx context.Context, msg *Message) error {
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now()
	}
	return s.db.WithContext(ctx).Save(msg).Error
}

// ListMessages 列出线程的消息（按时间正序）。
func (s *SQLiteStore) ListMessages(ctx context.Context, threadID int64) ([]Message, error) {
	var messages []Message
	if err := s.db.WithContext(ctx).Where("thread_id = ?", threadID).Order("created_at ASC, id ASC").Find(&messages).Error; err != nil {
		return nil, err
	}
	return messages, nil
}

// UpdateMessage 更新消息（parts/status/error）。
func (s *SQLiteStore) UpdateMessage(ctx context.Context, msg *Message) error {
	update := func(tx *gorm.DB) error {
		result := tx.Model(&Message{}).Where("id = ?", msg.ID).Updates(map[string]any{
			"parts":                  msg.Parts,
			"status":                 msg.Status,
			"error":                  msg.Error,
			"retrieval_rerank_score": msg.RetrievalConfidence,
			"last_seq":               msg.LastSeq,
		})
		if result.Error == nil && result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return result.Error
	}
	db := s.db.WithContext(ctx)
	if msg.Status != MessageStatusCompleted && msg.Status != MessageStatusCancelled {
		return update(db)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := update(tx); err != nil {
			return err
		}
		if msg.Status == MessageStatusCompleted && msg.MemoryQuestionID > 0 {
			job := MemoryJob{
				ReplyID: msg.ID, ThreadID: msg.ThreadID, QuestionID: msg.MemoryQuestionID, AvailableAt: time.Now().UTC(),
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&job).Error; err != nil {
				return err
			}
		}
		return deleteExecutionHistory(tx, tx.Model(&Message{}).Select("id").Where("id = ?", msg.ID))
	})
}

// ClaimMemoryJob 在单条 SQLite 语句中领用可执行任务，租约过期后可重新领用。
func (s *SQLiteStore) ClaimMemoryJob(ctx context.Context, now time.Time, lease time.Duration) (*MemoryJob, error) {
	const maxAttempts = 5
	var job MemoryJob
	res := s.db.WithContext(ctx).Raw(`UPDATE memory_jobs SET available_at = ?, claim_version = claim_version + 1, attempts = attempts + 1
		WHERE reply_id = (SELECT reply_id FROM memory_jobs
			WHERE available_at <= ? AND attempts < ? ORDER BY available_at, reply_id LIMIT 1)
		RETURNING reply_id, thread_id, question_id, available_at, claim_version, attempts`, now.Add(lease), now, maxAttempts).Scan(&job)
	if res.Error != nil || res.RowsAffected == 0 {
		return nil, res.Error
	}
	return &job, nil
}

// FinishMemoryJob 删除已完成任务，失败任务留待退避后重试。
func (s *SQLiteStore) FinishMemoryJob(ctx context.Context, job *MemoryJob, retryAt *time.Time) error {
	query := s.db.WithContext(ctx).Where("reply_id = ? AND claim_version = ?", job.ReplyID, job.ClaimVersion)
	if retryAt == nil {
		return query.Delete(&MemoryJob{}).Error
	}
	return query.Model(&MemoryJob{}).Update("available_at", *retryAt).Error
}

// ThreadOwner 供已领用的内部任务恢复账户作用域。
func (s *SQLiteStore) ThreadOwner(ctx context.Context, threadID int64) (int64, error) {
	var thread Thread
	err := s.db.WithContext(ctx).Select("user_id").First(&thread, threadID).Error
	return thread.UserID, err
}

// AddModelUsage 原子累加并行子任务和主循环的用量，独立于恢复断点的生命周期。
func (s *SQLiteStore) AddModelUsage(ctx context.Context, replyID int64, usage ModelUsage) error {
	return s.db.WithContext(ctx).Model(&Message{}).Where("id = ? AND role = ?", replyID, "assistant").Updates(map[string]any{
		"model_calls":           gorm.Expr("model_calls + ?", usage.Calls),
		"reported_calls":        gorm.Expr("reported_calls + ?", usage.ReportedCalls),
		"input_tokens":          gorm.Expr("input_tokens + ?", usage.InputTokens),
		"output_tokens":         gorm.Expr("output_tokens + ?", usage.OutputTokens),
		"cache_reported_calls":  gorm.Expr("cache_reported_calls + ?", usage.CacheReportedCalls),
		"cached_input_tokens":   gorm.Expr("cached_input_tokens + ?", usage.CachedInputTokens),
		"uncached_input_tokens": gorm.Expr("uncached_input_tokens + ?", usage.UncachedInputTokens),
	}).Error
}

// deleteExecutionHistory 随回复完成、主动取消或会话删除清理恢复专用内容。
func deleteExecutionHistory(tx *gorm.DB, replyIDs *gorm.DB) error {
	if err := tx.Where("reply_id IN (?)", replyIDs).Delete(&ToolOutcome{}).Error; err != nil {
		return err
	}
	if err := tx.Where("reply_id IN (?)", replyIDs).Delete(&TaskOutcome{}).Error; err != nil {
		return err
	}
	if err := tx.Where("reply_id IN (?)", replyIDs).Delete(&TaskDispatch{}).Error; err != nil {
		return err
	}
	if err := tx.Where("reply_id IN (?)", replyIDs).Delete(&TurnBudget{}).Error; err != nil {
		return err
	}
	return tx.Where("reply_id IN (?)", replyIDs).Delete(&ModelStep{}).Error
}

// SetFeedback 校验会话归属和回复状态后更新单条反馈。
func (s *SQLiteStore) SetFeedback(ctx context.Context, threadID, messageID, userID int64, feedback int16) error {
	result := s.db.WithContext(ctx).Model(&Message{}).
		Where("id = ? AND thread_id = ? AND role = ? AND status = ?", messageID, threadID, "assistant", MessageStatusCompleted).
		Where("EXISTS (SELECT 1 FROM threads WHERE id = messages.thread_id AND user_id = ?)", userID).
		Update("feedback", feedback)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// AvgRetrievalConfidence 计算指定 UTC 日期内已完成回复的重排分数均值。
func (s *SQLiteStore) AvgRetrievalConfidence(ctx context.Context, date string) (*float64, error) {
	var stats struct{ Average *float64 }
	err := s.db.WithContext(ctx).Model(&Message{}).
		Select("AVG(retrieval_rerank_score) AS average").
		Where("role = ? AND status = ? AND date(created_at) = ?", "assistant", MessageStatusCompleted, date).
		Scan(&stats).Error
	return stats.Average, err
}

// CountFeedback 在同一个查询快照下统计两类回复反馈。
func (s *SQLiteStore) CountFeedback(ctx context.Context) (helpful, unhelpful int64, err error) {
	err = s.db.WithContext(ctx).Model(&Message{}).
		Select("COUNT(CASE WHEN feedback = ? THEN 1 END), COUNT(CASE WHEN feedback = ? THEN 1 END)", FeedbackHelpful, FeedbackUnhelpful).
		Where("role = ? AND status = ?", "assistant", MessageStatusCompleted).
		Row().Scan(&helpful, &unhelpful)
	return
}

// GetMessage 获取单条消息（含线程归属校验）。
func (s *SQLiteStore) GetMessage(ctx context.Context, messageID, threadID int64) (*Message, error) {
	var msg Message
	if err := s.db.WithContext(ctx).Where("id = ? AND thread_id = ?", messageID, threadID).First(&msg).Error; err != nil {
		return nil, err
	}
	return &msg, nil
}

// LatestReply 读取当前会话最近一次回复的快照。
func (s *SQLiteStore) LatestReply(ctx context.Context, threadID int64) (*Message, error) {
	var msg Message
	err := s.db.WithContext(ctx).Where("thread_id = ? AND role = ?", threadID, "assistant").
		Order("id DESC").Take(&msg).Error
	return &msg, err
}

// CleanupStale 清理启动时残留的 generating 状态消息（上次异常退出遗留）。
func (s *SQLiteStore) CleanupStale(ctx context.Context, keepReplies ...int64) (int64, error) {
	var affected int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		stale := tx.Model(&Message{}).Where("status = ?", MessageStatusGenerating)
		if len(keepReplies) > 0 {
			stale = stale.Where("id NOT IN ?", keepReplies)
		}
		result := stale.Updates(map[string]any{"status": MessageStatusFailed, "error": "服务重启，生成已中断"})
		if result.Error != nil {
			return result.Error
		}
		affected = result.RowsAffected
		return tx.Model(&ToolCallTrace{}).Where("status = ?", "running").
			Updates(map[string]any{"status": "interrupted", "finished_at": time.Now().UTC()}).Error
	})
	return affected, err
}

// PartsToJSON 将 parts 数组序列化为 JSON 字符串（存 Message.Parts）。
func PartsToJSON(parts []MessagePart) (string, error) {
	data, err := json.Marshal(parts)
	if err != nil {
		return "[]", err
	}
	return string(data), nil
}

// ParseParts 从 JSON 字符串解析 parts 数组。
func ParseParts(partsJSON string) ([]MessagePart, error) {
	var parts []MessagePart
	if err := json.Unmarshal([]byte(partsJSON), &parts); err != nil {
		return nil, err
	}
	return parts, nil
}

// 确保 SQLiteStore 实现 ChatStore 接口（编译时校验）。
var _ ChatStore = (*SQLiteStore)(nil)

// UpsertMessage 使用 upsert 语义保存消息（若存在则更新，避免主键冲突）。
func (s *SQLiteStore) UpsertMessage(ctx context.Context, msg *Message) error {
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"parts", "status", "error"}),
	}).Create(msg).Error
}
