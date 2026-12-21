// Package store_test 验证 SQLite ChatStore 的 CRUD + 并发语义。
// 真实 SQLite 文件操作，无 mock。
package store_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"cognik/internal/agent/store"

	"github.com/stretchr/testify/require"
)

// newTestStore 创建内存 SQLite 测试存储（无文件锁问题）。
// 每个测试用唯一 DB 名避免 shared cache 污染。
var testDBCounter int

func newTestStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	testDBCounter++
	dbName := fmt.Sprintf("file:test%d?mode=memory&cache=shared", testDBCounter)
	s, err := store.NewSQLiteStore(dbName)
	if err != nil {
		t.Fatalf("NewSQLiteStore 失败: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// 过期执行者不能删除或推迟另一个 SQLite 连接已接管的任务。
func TestMemoryJobExpiredClaimCannotFinalizeNewLease(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "memory.db")
	first, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	second, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	ctx := t.Context()
	now := time.Now().UTC()
	seed := store.MemoryJob{ReplyID: 2, ThreadID: 1, QuestionID: 1, AvailableAt: now}
	require.NoError(t, first.DB().Create(&seed).Error)
	old, err := first.ClaimMemoryJob(ctx, now, time.Second)
	require.NoError(t, err)
	require.NotNil(t, old)
	active, err := second.ClaimMemoryJob(ctx, now.Add(time.Second), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, active)
	require.Equal(t, old.ClaimVersion+1, active.ClaimVersion)

	delay := now.Add(time.Hour)
	require.NoError(t, first.FinishMemoryJob(ctx, old, &delay))
	require.NoError(t, first.FinishMemoryJob(ctx, old, nil))
	var current store.MemoryJob
	require.NoError(t, second.DB().First(&current, active.ReplyID).Error)
	require.Equal(t, active.ClaimVersion, current.ClaimVersion)
	require.Equal(t, active.Attempts, current.Attempts)
	require.True(t, active.AvailableAt.Equal(current.AvailableAt))
	require.NoError(t, second.FinishMemoryJob(ctx, active, nil))
	require.Error(t, first.DB().First(&current, active.ReplyID).Error)
}

func TestMemoryJobCrashLimit(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC()
	require.NoError(t, s.DB().Create(&store.MemoryJob{ReplyID: 2, ThreadID: 1, QuestionID: 1, AvailableAt: now}).Error)
	for i := 1; i <= 5; i++ {
		job, err := s.ClaimMemoryJob(ctx, now, time.Second)
		require.NoError(t, err)
		require.NotNil(t, job)
		require.Equal(t, i, job.Attempts)
		now = now.Add(time.Second)
		if i == 1 {
			require.NoError(t, s.FinishMemoryJob(ctx, job, &now))
		}
	}
	job, err := s.ClaimMemoryJob(ctx, now, time.Second)
	require.NoError(t, err)
	require.Nil(t, job)
}

// TestAvgRetrievalConfidence 验证统计只纳入指定 UTC 日期内已完成的有分数回复。
func TestAvgRetrievalConfidence(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	thread, err := s.CreateThread(ctx, 1, "检索分数")
	require.NoError(t, err)
	utcDay := time.Date(2026, 12, 6, 0, 15, 0, 0, time.UTC)
	zero, high := 0.0, 0.8
	save := func(role, status string, score *float64, at time.Time) {
		t.Helper()
		require.NoError(t, s.SaveMessage(ctx, &store.Message{
			ThreadID: thread.ID, Role: role, Status: status, Parts: "[]",
			RetrievalConfidence: score, CreatedAt: at,
		}))
	}
	save("assistant", store.MessageStatusCompleted, nil, utcDay)
	save("assistant", store.MessageStatusFailed, &high, utcDay)
	save("user", store.MessageStatusCompleted, &high, utcDay)
	save("assistant", store.MessageStatusCompleted, &high, utcDay.AddDate(0, 0, -1))
	avg, err := s.AvgRetrievalConfidence(ctx, "2026-12-06")
	require.NoError(t, err)
	require.Nil(t, avg)
	save("assistant", store.MessageStatusCompleted, &zero, utcDay)
	avg, err = s.AvgRetrievalConfidence(ctx, "2026-12-06")
	require.NoError(t, err)
	require.NotNil(t, avg)
	require.Zero(t, *avg)
	save("assistant", store.MessageStatusCompleted, &high, utcDay)
	avg, err = s.AvgRetrievalConfidence(ctx, "2026-12-06")
	require.NoError(t, err)
	require.NotNil(t, avg)
	require.InDelta(t, 0.4, *avg, 1e-9)
}

// TestFeedbackSchemaMigration 从缺少反馈和检索分数字段的数据库打开已有对话。
func TestFeedbackSchemaMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	ctx := t.Context()
	legacy, err := store.NewSQLiteStore(path)
	require.NoError(t, err)
	thread, err := legacy.CreateThread(ctx, 1, "历史对话")
	require.NoError(t, err)
	reply := store.Message{ThreadID: thread.ID, Role: "assistant", Status: store.MessageStatusCompleted, Parts: `[{"type":"text","content":"旧回答"}]`}
	require.NoError(t, legacy.SaveMessage(ctx, &reply))
	require.NoError(t, legacy.DB().Exec("ALTER TABLE messages DROP COLUMN feedback").Error)
	require.NoError(t, legacy.DB().Exec("ALTER TABLE messages RENAME COLUMN retrieval_rerank_score TO retrieval_confidence").Error)
	require.NoError(t, legacy.DB().Exec("UPDATE messages SET retrieval_confidence = 1 WHERE id = ?", reply.ID).Error)
	require.NoError(t, legacy.Close())

	current, err := store.NewSQLiteStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, current.Close()) })
	msg, err := current.GetMessage(ctx, reply.ID, thread.ID)
	require.NoError(t, err)
	require.Equal(t, reply.Parts, msg.Parts)
	require.Equal(t, store.FeedbackNone, msg.Feedback)
	require.Nil(t, msg.RetrievalConfidence)
	avg, err := current.AvgRetrievalConfidence(ctx, time.Now().UTC().Format(time.DateOnly))
	require.NoError(t, err)
	require.Nil(t, avg)
	require.NoError(t, current.SetFeedback(ctx, thread.ID, reply.ID, thread.UserID, store.FeedbackHelpful))
}

// 升级旧会话时保留已记录的用量，旧回执的缓存明细保持未知。
func TestModelUsageCacheSchemaMigration(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "legacy.db")
	ctx := t.Context()
	legacy, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	thread, err := legacy.CreateThread(ctx, 1, "历史对话")
	require.NoError(t, err)
	original := store.ModelUsage{Calls: 2, ReportedCalls: 1, InputTokens: 37, OutputTokens: 11}
	reply := store.Message{
		ThreadID: thread.ID, Role: "assistant", Status: store.MessageStatusCompleted,
		Parts: "[]", ModelUsage: original,
	}
	require.NoError(t, legacy.SaveMessage(ctx, &reply))
	for _, column := range []string{"cache_reported_calls", "cached_input_tokens", "uncached_input_tokens"} {
		require.NoError(t, legacy.DB().Exec("ALTER TABLE messages DROP COLUMN "+column).Error)
	}
	require.NoError(t, legacy.Close())

	current, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, current.Close()) })
	msg, err := current.GetMessage(ctx, reply.ID, thread.ID)
	require.NoError(t, err)
	require.Equal(t, original, msg.ModelUsage)
}

func TestThread_CreateAndGet(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	thread, err := s.CreateThread(ctx, 1, "测试对话")
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if thread.ID == 0 {
		t.Fatal("Thread ID 不应为 0")
	}
	if thread.Title != "测试对话" {
		t.Errorf("Title 应为 '测试对话'，得到 %s", thread.Title)
	}

	// GetThread（正确用户）
	got, err := s.GetThread(ctx, thread.ID, 1)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if got.Title != "测试对话" {
		t.Errorf("Title 不匹配")
	}

	// GetThread（错误用户 → 应失败）
	_, err = s.GetThread(ctx, thread.ID, 999)
	if err == nil {
		t.Fatal("错误用户应无法获取线程")
	}
}

func TestThread_CreateDefaultTitle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	thread, _ := s.CreateThread(ctx, 1, "")
	if thread.Title != "新对话" {
		t.Errorf("空标题应默认 '新对话'，得到 %s", thread.Title)
	}
}

func TestThread_List(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	s.CreateThread(ctx, 1, "A")
	s.CreateThread(ctx, 1, "B")
	s.CreateThread(ctx, 2, "C") // 其他用户

	threads, err := s.ListThreads(ctx, 1)
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	if len(threads) != 2 {
		t.Errorf("用户 1 应有 2 个线程，得到 %d", len(threads))
	}
}

func TestThread_Delete(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	thread, _ := s.CreateThread(ctx, 1, "测试")
	s.SaveMessage(ctx, &store.Message{ThreadID: thread.ID, Role: "user", Parts: "[]"})

	if err := s.DeleteThread(ctx, thread.ID, 2); err == nil {
		t.Fatal("其他用户不能删除此线程")
	}
	if msgs, err := s.ListMessages(ctx, thread.ID); err != nil || len(msgs) != 1 {
		t.Fatalf("所有权校验失败后应保留线程消息，消息数 %d，错误 %v", len(msgs), err)
	}

	if err := s.DeleteThread(ctx, thread.ID, 1); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	if _, err := s.GetThread(ctx, thread.ID, 1); err == nil {
		t.Fatal("删除后应无法获取")
	}
	msgs, _ := s.ListMessages(ctx, thread.ID)
	if len(msgs) != 0 {
		t.Errorf("删除线程应级联删除消息，剩余 %d", len(msgs))
	}
}

// 历史窗口是否包含上一问，都应按同一线程继承检索范围。
func TestSaveTurnPersistsFollowUpScope(t *testing.T) {
	file := filepath.Join(t.TempDir(), "scope.db")
	s, err := store.NewSQLiteStore(file)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	ctx := t.Context()
	thread, err := s.CreateThread(ctx, 1, "")
	require.NoError(t, err)
	other, err := s.CreateThread(ctx, 1, "")
	require.NoError(t, err)
	for _, tc := range []struct {
		id    int64
		query string
		local bool
	}{
		{thread.ID, "仅查库，如何审批？", true},
		{other.ID, "那下一步呢？", false},
		{thread.ID, "那下一步呢？", true},
		{thread.ID, "审批人呢？", true},
		{thread.ID, "需要哪些材料？", true},
		{thread.ID, "请问找谁签字？", true},
		{thread.ID, "多久能办好？", true},
		{thread.ID, "帮我整理成表格", true},
		{thread.ID, "能把刚才的办理步骤做成清单吗？", true},
		{thread.ID, "入口链接发我一下", true},
		{thread.ID, "被退回后怎么办？", true},
		{thread.ID, "还要补交什么证明？", true},
		{thread.ID, "Can you summarize that in English?", true},
		{thread.ID, "Where do I submit it?", true},
		{thread.ID, "Where do I submit a GitHub issue?", false},
		{thread.ID, "仅限本地检索，审批要求是什么？", true},
		{thread.ID, "如何提交 GitHub issue？", false},
		{thread.ID, "Docker 安装需要哪些材料？", false},
		{thread.ID, "差旅报销找谁签字？", true},
		{thread.ID, "查询公开的 Git 版本文档", false},
		{thread.ID, "继续", false},
	} {
		parts, err := store.PartsToJSON([]store.MessagePart{{Type: store.PartText, Content: tc.query}})
		require.NoError(t, err)
		q := &store.Message{Role: "user", Parts: parts}
		limit := 1
		if tc.query == "需要哪些材料？" || tc.query == "继续" {
			limit = 6
		}
		_, err = s.SaveTurn(ctx, tc.id, 1, "", limit, q, &store.Message{Role: "assistant", Parts: "[]"})
		require.NoError(t, err)
		require.Equal(t, tc.local, q.LocalOnly, tc.query)
		if tc.id == thread.ID && tc.query == "那下一步呢？" {
			require.NoError(t, s.Close())
			reopened, err := store.NewSQLiteStore(file)
			require.NoError(t, err)
			s = reopened
		}
		saved, err := s.GetMessage(ctx, q.ID, tc.id)
		require.NoError(t, err)
		require.Equal(t, tc.local, saved.LocalOnly, tc.query)
	}
}

// TestSaveTurnChecksOwnership 验证会话消息成对写入，非所有者不能写入消息或修改标题。
func TestSaveTurnChecksOwnership(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	thread, err := s.CreateThread(ctx, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	question := &store.Message{Role: "user", Parts: `[{"type":"text","content":"第一问"}]`}
	reply := &store.Message{Role: "assistant", Parts: `[{"type":"text","content":"第一答"}]`, Status: store.MessageStatusCompleted}
	if _, err := s.SaveTurn(ctx, thread.ID, 2, "其他用户", 10, question, reply); err == nil {
		t.Fatal("其他用户不能写入此线程")
	}
	history, err := s.SaveTurn(ctx, thread.ID, 1, "第一条提问", 10, question, reply)
	require.NoError(t, err)
	require.Empty(t, history)
	msgs, err := s.ListMessages(ctx, thread.ID)
	if err != nil || len(msgs) != 2 || msgs[0].ID != question.ID || msgs[1].ID != reply.ID {
		t.Fatalf("消息应成对写入并返回 ID，消息数 %d，错误 %v", len(msgs), err)
	}
	updated, err := s.GetThread(ctx, thread.ID, 1)
	if err != nil || updated.Title != "第一条提问" {
		t.Fatalf("首轮提问应更新会话标题，线程 %v，错误 %v", updated, err)
	}
	history, err = s.SaveTurn(ctx, thread.ID, 1, "第二条提问", 10,
		&store.Message{Role: "user", Parts: "[]"}, &store.Message{Role: "assistant", Parts: "[]"})
	require.NoError(t, err)
	require.Len(t, history, 2)
	require.Equal(t, "user", history[0].Role)
	require.Equal(t, question.Parts, history[0].Parts)
	require.Equal(t, "assistant", history[1].Role)
	require.Equal(t, reply.Parts, history[1].Parts)
}

func TestMessage_SaveAndList(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	thread, _ := s.CreateThread(ctx, 1, "测试")

	parts, _ := store.PartsToJSON([]store.MessagePart{
		{Type: store.PartText, Content: "你好"},
	})
	msg := &store.Message{
		ThreadID: thread.ID, Role: "user", Parts: parts,
		Status: store.MessageStatusCompleted,
	}
	if err := s.SaveMessage(ctx, msg); err != nil {
		t.Fatalf("SaveMessage: %v", err)
	}
	if msg.ID == 0 {
		t.Fatal("Message ID 不应为 0")
	}

	msgs, _ := s.ListMessages(ctx, thread.ID)
	if len(msgs) != 1 {
		t.Fatalf("应有 1 条消息，得到 %d", len(msgs))
	}
	parsed, _ := store.ParseParts(msgs[0].Parts)
	if len(parsed) != 1 || parsed[0].Content != "你好" {
		t.Errorf("parts 解析不匹配: %+v", parsed)
	}
}

func TestMessage_UpdateStatus(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	thread, _ := s.CreateThread(ctx, 1, "测试")
	msg := &store.Message{
		ThreadID: thread.ID, Role: "assistant", Parts: "[]",
		Status: store.MessageStatusGenerating,
	}
	s.SaveMessage(ctx, msg)

	msg.Status = store.MessageStatusCompleted
	msg.Parts = `[{"type":"text","content":"done"}]`
	if err := s.UpdateMessage(ctx, msg); err != nil {
		t.Fatalf("UpdateMessage: %v", err)
	}

	got, _ := s.GetMessage(ctx, msg.ID, thread.ID)
	if got.Status != store.MessageStatusCompleted {
		t.Errorf("Status 应为 completed，得到 %s", got.Status)
	}
}

func TestCleanupStale(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	thread, _ := s.CreateThread(ctx, 1, "测试")
	s.SaveMessage(ctx, &store.Message{ThreadID: thread.ID, Role: "assistant", Parts: "[]", Status: store.MessageStatusGenerating})
	s.SaveMessage(ctx, &store.Message{ThreadID: thread.ID, Role: "user", Parts: "[]", Status: store.MessageStatusCompleted})

	count, err := s.CleanupStale(ctx)
	if err != nil {
		t.Fatalf("CleanupStale: %v", err)
	}
	if count != 1 {
		t.Errorf("应清理 1 条 generating 消息，得到 %d", count)
	}
	msgs, _ := s.ListMessages(ctx, thread.ID)
	for _, m := range msgs {
		if m.Status == store.MessageStatusGenerating {
			t.Error("不应有残留 generating 消息")
		}
	}
}

func TestConcurrentAccess(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	thread, _ := s.CreateThread(ctx, 1, "并发测试")

	// 并发写入 10 条消息
	done := make(chan struct{})
	for i := 0; i < 10; i++ {
		go func(n int) {
			defer func() { done <- struct{}{} }()
			s.SaveMessage(ctx, &store.Message{
				ThreadID: thread.ID, Role: "user", Parts: "[]",
				Status: store.MessageStatusCompleted,
			})
		}(i)
	}
	for i := 0; i < 10; i++ {
		<-done
	}
	// SQLite 默认串行写，给一点时间提交
	time.Sleep(100 * time.Millisecond)
	msgs, _ := s.ListMessages(ctx, thread.ID)
	if len(msgs) != 10 {
		t.Errorf("应有 10 条消息，得到 %d", len(msgs))
	}
}

func TestThreadUsageIsolation(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	a, err := s.CreateThread(ctx, 1, "当前会话")
	require.NoError(t, err)
	b, err := s.CreateThread(ctx, 2, "其他账号")
	require.NoError(t, err)
	usage, err := s.ThreadUsage(ctx, a.ID)
	require.NoError(t, err)
	require.Zero(t, usage)
	one := store.ModelUsage{Calls: 1, ReportedCalls: 1, InputTokens: 10, OutputTokens: 5, CacheReportedCalls: 1, CachedInputTokens: 7, UncachedInputTokens: 3}
	for _, id := range []int64{a.ID, b.ID} {
		require.NoError(t, s.SaveMessage(ctx, &store.Message{ThreadID: id, Role: "assistant", Parts: "[]", ModelUsage: one}))
	}
	require.NoError(t, s.SaveMessage(ctx, &store.Message{ThreadID: a.ID, Role: "assistant", Parts: "[]", ModelUsage: store.ModelUsage{Calls: 1}}))
	usage, err = s.ThreadUsage(ctx, a.ID)
	require.NoError(t, err)
	one.Calls++
	require.Equal(t, one, usage)
}
