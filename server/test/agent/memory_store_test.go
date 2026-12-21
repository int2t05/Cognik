// Package agent_test 验证 Agent 记忆存储（FileMemoryStore）的核心行为。
// 真实文件操作，无 mock。
package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/tools"

	"github.com/stretchr/testify/require"
)

// 复盘保留已有摘要、同时间戳的剩余记忆及模型生成期间的新写入。
func TestAutoDreamPreservesSummaryAndResumesBatches(t *testing.T) {
	root := t.TempDir()
	files := tools.NewFileMemoryStore(root, 100)
	ctx := agent.WithUserID(t.Context(), 7)
	_, err := files.Remember(ctx, "已有运行经验", "global", agent.AccountReviewKey, 5, "")
	require.NoError(t, err)
	oldTime := time.Now().Add(-time.Hour)
	summaryPath := filepath.Join(agent.AccountMemoryRoot(root, 7), "global", agent.AccountReviewKey+".md")
	require.NoError(t, os.Chtimes(summaryPath, oldTime, oldTime))
	for i := 1; i <= 5; i++ {
		key, err := files.Remember(ctx, fmt.Sprintf("经验-%02d", i), "session", fmt.Sprintf("note-%02d", i), 5, "41")
		require.NoError(t, err)
		notePath := filepath.Join(agent.AccountMemoryRoot(root, 7), "sessions", "41", key+".md")
		require.NoError(t, os.Chtimes(notePath, oldTime, oldTime))
	}
	_, err = files.Remember(ctx, "另一会话经验", "session", "note-a", 5, "42")
	require.NoError(t, err)
	_, err = files.Remember(agent.WithUserID(t.Context(), 8), "其他账户的经验", "session", "note-a", 5, "43")
	require.NoError(t, err)

	type requestCapture struct {
		body string
		err  error
	}
	captures := make(chan requestCapture, 3)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var input struct{ Messages []*llm.Message }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Messages) == 0 {
			http.Error(w, "无效请求", http.StatusBadRequest)
			return
		}
		call := calls.Add(1)
		capture := requestCapture{body: input.Messages[len(input.Messages)-1].Content}
		if call == 1 {
			_, capture.err = files.Remember(ctx, "复盘期间到达的经验", "session", "note-late", 5, "43")
			if capture.err == nil {
				// 还原工具可能保留旧目录时间，新文件仍需按自身时间参加复盘。
				dir := filepath.Join(agent.AccountMemoryRoot(root, 7), "sessions", "43")
				capture.err = os.Chtimes(dir, oldTime.Add(-time.Minute), oldTime.Add(-time.Minute))
			}
		}
		captures <- capture
		if call == 2 {
			http.Error(w, "临时失败", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"已合并第%d批\"}}]}\n\ndata: [DONE]\n\n", call)
	}))
	defer provider.Close()
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture", Timeout: 3 * time.Second})
	getModel := func() *llm.ChatModel { return model }
	review := agent.NewAutoDream(root, files, getModel, time.Minute, 2)

	require.NoError(t, review.MaybeConsolidate(ctx))
	first := <-captures
	require.NoError(t, first.err)
	require.Contains(t, first.body, "已有运行经验")
	require.Contains(t, first.body, "经验-04")
	require.NotContains(t, first.body, "经验-05")
	require.NotContains(t, first.body, "复盘期间到达的经验")
	initial, err := files.ReadAccountReview(ctx)
	require.NoError(t, err)
	require.True(t, initial.HasBacklog)
	require.Equal(t, "41/note-04", initial.EntryKey)

	// 新实例从已提交的复盘游标继续。失败不修改摘要与游标。
	review = agent.NewAutoDream(root, tools.NewFileMemoryStore(root, 100), getModel, time.Minute, 4)
	require.Error(t, review.MaybeConsolidate(ctx))
	retry := <-captures
	unchanged, err := files.ReadAccountReview(ctx)
	require.NoError(t, err)
	require.Equal(t, initial, unchanged)
	require.NoError(t, review.MaybeConsolidate(ctx))
	final := <-captures
	require.Equal(t, retry.body, final.body)
	require.Contains(t, final.body, "已合并第1批")
	require.Contains(t, final.body, "经验-05")
	require.Contains(t, final.body, "另一会话经验")
	require.Contains(t, final.body, "复盘期间到达的经验")
	require.NotContains(t, final.body, "其他账户的经验")
	require.NotContains(t, final.body, "经验-04")
	saved, err := files.ReadAccountReview(ctx)
	require.NoError(t, err)
	require.Equal(t, "已合并第3批", saved.Summary)
	require.False(t, saved.HasBacklog)
	require.NoError(t, review.MaybeConsolidate(ctx))
	require.EqualValues(t, 3, calls.Load())
}

// 用户在生成期间编辑摘要时，过期的生成结果不能覆盖新正文。
func TestAccountReviewRejectsStaleSummary(t *testing.T) {
	ctx := agent.WithUserID(t.Context(), 7)
	files := tools.NewFileMemoryStore(t.TempDir(), 20)
	_, err := files.Remember(ctx, "编辑前", "global", agent.AccountReviewKey, 5, "")
	require.NoError(t, err)
	previous, err := files.ReadAccountReview(ctx)
	require.NoError(t, err)
	require.NoError(t, files.Update(ctx, "global", agent.AccountReviewKey, "人工编辑", ""))
	next := agent.ReviewCheckpoint{
		Summary: "过期复盘", ReviewedAt: time.Now(), EntryUpdatedAt: time.Now(), EntryKey: "41/note",
	}
	require.ErrorContains(t, files.SaveAccountReview(ctx, previous, next), "已变更")
	current, err := files.ReadAccountReview(ctx)
	require.NoError(t, err)
	require.Equal(t, "人工编辑", current.Summary)
	require.Empty(t, current.EntryKey)
}

// 各存储实例只允许同一旧游标被成功提交一次。
func TestAccountReviewOnlyOneConcurrentCommit(t *testing.T) {
	root := t.TempDir()
	for round := range 4 {
		ctx := agent.WithUserID(t.Context(), int64(round+1))
		start := make(chan struct{})
		results := make(chan error, 8)
		for worker := range 8 {
			files := tools.NewFileMemoryStore(root, 20)
			go func() {
				<-start
				now := time.Now()
				results <- files.SaveAccountReview(ctx, agent.ReviewCheckpoint{}, agent.ReviewCheckpoint{
					Summary: fmt.Sprintf("候选复盘 %d", worker), ReviewedAt: now, EntryUpdatedAt: now, EntryKey: "1/note",
				})
			}()
		}
		close(start)
		var winners int
		for range 8 {
			err := <-results
			if err == nil {
				winners++
			} else {
				require.ErrorContains(t, err, "复盘正文或游标已变更")
			}
		}
		require.Equal(t, 1, winners)
	}
}

func TestAutoDreamSkipsConcurrentModelCallAndAllowsManualEdit(t *testing.T) {
	ctx, cancel := context.WithTimeout(agent.WithUserID(t.Context(), 7), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	firstStore := tools.NewFileMemoryStore(root, 20)
	secondStore := tools.NewFileMemoryStore(root, 20)
	_, err := firstStore.Remember(ctx, "已有摘要", "global", agent.AccountReviewKey, 5, "")
	require.NoError(t, err)
	_, err = firstStore.Remember(ctx, "新经验", "session", "note", 5, "1")
	require.NoError(t, err)

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"新的归纳\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	defer close(release)
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	getModel := func() *llm.ChatModel { return model }
	first := agent.NewAutoDream(root, firstStore, getModel, time.Nanosecond, 1)
	second := agent.NewAutoDream(root, secondStore, getModel, time.Nanosecond, 1)
	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()
	finished := make(chan error, 1)
	go func() { finished <- first.MaybeConsolidate(workCtx) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("首次复盘未到达模型服务")
	}

	require.NoError(t, second.MaybeConsolidate(ctx))
	require.EqualValues(t, 1, calls.Load())
	require.NoError(t, secondStore.Update(ctx, "global", agent.AccountReviewKey, "人工修改后的摘要", ""))
	stopWork()
	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("取消后复盘未退出")
	}
	checkpoint, err := secondStore.ReadAccountReview(ctx)
	require.NoError(t, err)
	require.Equal(t, "人工修改后的摘要", checkpoint.Summary)
	require.NoError(t, second.MaybeConsolidate(ctx))
	require.EqualValues(t, 2, calls.Load())
}

// TestMemoryReceiptRecovery 验证索引重建失败后的重放以及后续写入保护。
func TestMemoryReceiptRecovery(t *testing.T) {
	root := t.TempDir()
	base := agent.WithTurnID(agent.WithUserID(t.Context(), 7), "memory-fixture-turn")
	remember := agent.WithToolInvocation(base, 0, 0)
	update := agent.WithToolInvocation(base, 1, 0)
	forget := agent.WithToolInvocation(base, 2, 0)
	s := tools.NewFileMemoryStore(root, 20)
	dir := filepath.Join(agent.AccountMemoryRoot(root, 7), "global")
	index := filepath.Join(dir, "MEMORY.md")
	require.NoError(t, os.MkdirAll(index, 0700))

	_, err := s.Remember(remember, "第一次内容\n第二行", "global", "note", 5, "")
	require.Error(t, err, "索引不能替换目录")
	// 正文和凭证已提交。新实例可用同一调用修复索引。
	require.NoError(t, os.Remove(index))
	s = tools.NewFileMemoryStore(root, 20)
	items, err := s.List(base, "global", "")
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "第一次内容 第二行", items[0].Description)
	_, err = s.Remember(remember, "第一次内容\n第二行", "global", "note", 5, "")
	require.NoError(t, err)
	require.FileExists(t, index)

	require.NoError(t, s.Update(update, "global", "note", "保留新内容", ""))
	_, err = s.Remember(remember, "第一次内容\n第二行", "global", "note", 5, "")
	require.NoError(t, err)
	results, err := s.Recall(base, "保留新内容", "global", 5, "")
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NotContains(t, results[0].Metadata, "operation_receipts")

	require.NoError(t, s.Forget(forget, "global", "note", ""))
	items, err = s.List(base, "global", "")
	require.NoError(t, err)
	require.Empty(t, items)
	_, err = s.Remember(agent.WithToolInvocation(base, 3, 0), "重新启用", "global", "note", 5, "")
	require.NoError(t, err)
	require.NoError(t, s.Forget(forget, "global", "note", ""))
	items, err = s.List(base, "global", "")
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "重新启用", items[0].Description)
}

func TestMemoryStore_IsolatesAccountsAndSessions(t *testing.T) {
	store, _ := newMemoryStore(t)
	first := agent.WithUserID(t.Context(), 1)
	second := agent.WithUserID(t.Context(), 2)
	if _, err := store.Remember(first, "private account memory", "global", "private-note", 5, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Remember(first, "private session memory", "session", "session-note", 5, "42"); err != nil {
		t.Fatal(err)
	}

	for _, check := range []struct {
		ctx     context.Context
		scope   string
		session string
		count   int
	}{
		{first, "global", "", 1},
		{second, "global", "", 0},
		{first, "session", "42", 1},
		{first, "session", "43", 0},
		{second, "session", "42", 0},
	} {
		entries, err := store.Recall(check.ctx, "private", check.scope, 5, check.session)
		if err != nil || len(entries) != check.count {
			t.Fatalf("范围 %s 会话 %s 应返回 %d 条，实际 %d 条，错误 %v", check.scope, check.session, check.count, len(entries), err)
		}
	}
}

// newMemoryStore 创建临时存储目录的 FileMemoryStore。
// root 含 "memory" 后缀（与生产 cfg.Memory.StorageRoot = {data_root}/memory 一致），
// memoryDir 在其下挂 global/sessions 子目录。
func newMemoryStore(t *testing.T) (*tools.FileMemoryStore, string) {
	t.Helper()
	dir := t.TempDir()
	return tools.NewFileMemoryStore(filepath.Join(dir, "memory"), 200), dir
}

// --- Remember ---

func TestMemoryStore_RememberGlobal(t *testing.T) {
	store, dir := newMemoryStore(t)
	ctx := context.Background()

	key, err := store.Remember(ctx, "PG 集群 3 节点流复制，主节点 192.168.1.10", "global", "pg-topology", 8, "")
	if err != nil {
		t.Fatalf("Remember 失败: %v", err)
	}
	if key != "pg-topology" {
		t.Errorf("key 应为 pg-topology，得到 %s", key)
	}

	// 验证文件已写入
	data, err := os.ReadFile(filepath.Join(dir, "memory/global/pg-topology.md"))
	if err != nil {
		t.Fatalf("记忆文件应存在: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "name: pg-topology") {
		t.Errorf("frontmatter 应含 name，得到:\n%s", content)
	}
	if !strings.Contains(content, "status: active") {
		t.Errorf("frontmatter 应含 status: active，得到:\n%s", content)
	}
	if !strings.Contains(content, "PG 集群 3 节点流复制") {
		t.Errorf("正文应含记忆文本，得到:\n%s", content)
	}

	// 验证 MEMORY.md 索引已更新
	idx, _ := os.ReadFile(filepath.Join(dir, "memory/global/MEMORY.md"))
	if !strings.Contains(string(idx), "pg-topology") {
		t.Errorf("MEMORY.md 应含 pg-topology 索引，得到:\n%s", string(idx))
	}
}

func TestMemoryStore_RememberSession(t *testing.T) {
	store, dir := newMemoryStore(t)
	ctx := context.Background()

	_, err := store.Remember(ctx, "排查 PG CPU 高，确认是 vacuum 未跑", "session", "pg-cpu-diag", 5, "sess-123")
	if err != nil {
		t.Fatalf("Remember session 失败: %v", err)
	}

	// 验证文件写入到 sessions/{id}/ 目录
	path := filepath.Join(dir, "memory/sessions/sess-123/pg-cpu-diag.md")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		t.Fatalf("会话记忆文件应存在: %s", path)
	}

	// 验证会话 MEMORY.md
	idx, _ := os.ReadFile(filepath.Join(dir, "memory/sessions/sess-123/MEMORY.md"))
	if !strings.Contains(string(idx), "pg-cpu-diag") {
		t.Errorf("会话 MEMORY.md 应含索引，得到:\n%s", string(idx))
	}
}

// --- Recall ---

func TestMemoryStore_RecallExactMatch(t *testing.T) {
	store, _ := newMemoryStore(t)
	ctx := context.Background()

	store.Remember(ctx, "PostgreSQL vacuum 需定期检查，上次 CPU 高因 vacuum 未跑", "global", "vacuum-pattern", 7, "")
	store.Remember(ctx, "Redis OOM 排障：检查 maxmemory 配置", "global", "redis-oom", 6, "")

	results, err := store.Recall(ctx, "vacuum", "global", 5, "")
	if err != nil {
		t.Fatalf("Recall 失败: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("应检索到 vacuum 相关记忆")
	}
	if results[0].Score < 1.0 {
		t.Errorf("精确匹配 score 应为 1.0，得到 %.2f", results[0].Score)
	}
	if !strings.Contains(results[0].Content, "vacuum") {
		t.Errorf("检索结果应含 vacuum，得到: %s", results[0].Content)
	}
}

func TestMemoryStore_RecallNoMatch(t *testing.T) {
	store, _ := newMemoryStore(t)
	ctx := context.Background()

	store.Remember(ctx, "PostgreSQL 排障", "global", "pg", 5, "")

	results, err := store.Recall(ctx, "kubernetes", "global", 5, "")
	if err != nil {
		t.Fatalf("Recall 失败: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("无匹配应返回空，得到 %d 条", len(results))
	}
}

func TestMemoryStore_RecallSkipsDisabled(t *testing.T) {
	store, _ := newMemoryStore(t)
	ctx := context.Background()

	store.Remember(ctx, "vacuum 定期检查", "global", "vacuum", 5, "")
	store.Forget(ctx, "global", "vacuum", "")

	results, err := store.Recall(ctx, "vacuum", "global", 5, "")
	if err != nil {
		t.Fatalf("Recall 失败: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("已失效记忆不应被检索到，得到 %d 条", len(results))
	}
}

func TestMemoryStore_RecallDescriptionMatch(t *testing.T) {
	store, _ := newMemoryStore(t)
	ctx := context.Background()

	store.Remember(ctx, "192.168.1.10 是主节点，流复制 3 节点", "global", "pg-topology", 8, "")

	// query 匹配 description（truncate 后的前 60 字符）而非正文
	results, err := store.Recall(ctx, "192.168", "global", 5, "")
	if err != nil {
		t.Fatalf("Recall 失败: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("应通过 description 匹配到记忆")
	}
}

func TestMemoryStore_RecallRanksBodyFirstAndHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "global")
	require.NoError(t, os.Mkdir(dir, 0o700))
	for name, content := range map[string]string{
		"a.md": "---\ndescription: 检索验收\n---\n旧正文",
		"b.md": "检索验收规则",
		"c.md": "---\nstatus: disabled\n---\n检索验收旧版本",
		"d.md": "检索验收例子",
		"e.md": "检索验收记录",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	files := tools.NewFileMemoryStore(root, 20)
	results, err := files.Recall(t.Context(), "检索验收", "global", 2, "")
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Equal(t, "b.md", filepath.Base(results[0].Source))
	require.Equal(t, "d.md", filepath.Base(results[1].Source))

	results, err = files.Recall(t.Context(), "检索验收", "global", 4, "")
	require.NoError(t, err)
	require.Len(t, results, 4)
	require.Equal(t, 0.5, results[3].Score)
	require.Equal(t, "a.md", filepath.Base(results[3].Source))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	results, err = files.Recall(ctx, "检索验收", "global", 2, "")
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, results)
}

// 验证跨越读取批次后仍按正文优先排列，并即时读取其他实例的更新。
func TestMemoryStore_RecallAcrossBatchesAndInstances(t *testing.T) {
	root := t.TempDir()
	ctx := agent.WithUserID(t.Context(), 7)
	dir := filepath.Join(agent.AccountMemoryRoot(root, 7), "global")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for i := range 64 {
		body := "常规运行说明"
		if i == 15 || i == 28 || i == 47 {
			body = "归档验收记录"
		}
		name := fmt.Sprintf("note-%02d.md", i)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "note-00.md"),
		[]byte("---\ndescription: 归档验收参考\n---\n常规说明"), 0o600))
	reader := tools.NewFileMemoryStore(root, 20)
	writer := tools.NewFileMemoryStore(root, 20)

	recall := func(query string) []tools.MemoryEntry {
		t.Helper()
		results, err := reader.Recall(ctx, query, "global", 4, "")
		require.NoError(t, err)
		return results
	}
	results := recall("归档验收")
	require.Len(t, results, 4)
	for i, name := range []string{"note-15.md", "note-28.md", "note-47.md", "note-00.md"} {
		require.Equal(t, name, filepath.Base(results[i].Source))
	}
	require.Equal(t, 0.5, results[3].Score)

	require.NoError(t, writer.Update(ctx, "global", "note-28", "新的恢复记录", ""))
	require.NoError(t, writer.Forget(ctx, "global", "note-47", ""))
	require.NoError(t, os.Remove(filepath.Join(dir, "note-15.md")))
	results = recall("归档验收")
	require.Len(t, results, 1)
	require.Equal(t, "note-00.md", filepath.Base(results[0].Source))
	results = recall("新的恢复记录")
	require.Len(t, results, 1)
	require.Equal(t, "note-28.md", filepath.Base(results[0].Source))

	other, err := reader.Recall(agent.WithUserID(t.Context(), 8), "新的恢复记录", "global", 4, "")
	require.NoError(t, err)
	require.Empty(t, other)
}

func TestMemoryStore_RecallLiteralPrefilter(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "global")
	require.NoError(t, os.Mkdir(dir, 0o700))
	data := "---\ndescription: 迁移 0987\noperation_receipts: 内部编号\n---\nPostgreSQL版本 16"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "db.md"), []byte(data), 0o600))
	files := tools.NewFileMemoryStore(root, 20)
	for q, want := range map[string]float64{"POSTGRESQL": 1, "postgresql版本 16": 1, "迁移 0987": 0.5, "内部编号": 0, "版本 17": 0} {
		hits, err := files.Recall(t.Context(), q, "global", 5, "")
		require.NoError(t, err)
		if want == 0 {
			require.Empty(t, hits, q)
			continue
		}
		require.Len(t, hits, 1, q)
		require.Equal(t, want, hits[0].Score, q)
	}
}

func TestMemoryStore_RecallExactBeforeSynonym(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "global")
	require.NoError(t, os.Mkdir(dir, 0700))
	for i := range 45 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("a%02d.md", i)), []byte("例会记录"), 0600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "z.md"), []byte("周会时间"), 0600))
	files := tools.NewFileMemoryStore(root, 20)
	hits, err := files.RecallEither(t.Context(), "周会", "例会", "global", 2, "")
	require.NoError(t, err)
	require.Len(t, hits, 2)
	require.Equal(t, "z.md", filepath.Base(hits[0].Source))
	require.Equal(t, "a00.md", filepath.Base(hits[1].Source))
}

func TestMemoryStore_RecallSynonym(t *testing.T) {
	files := tools.NewFileMemoryStore(t.TempDir(), 20)
	ctx := t.Context()
	_, err := files.Remember(ctx, "每周例会安排在星期三", "global", "meeting", 5, "")
	require.NoError(t, err)
	tool := tools.NewMemoryTool(files)
	for _, query := range []string{"周会", "例会"} {
		result, err := tool.Call(ctx, fmt.Sprintf(`{"action":"recall","scope":"global","query":%q,"synonym":"每周例会时间"}`, query), nil)
		require.NoError(t, err)
		require.Equal(t, "[1] score=1.000 meeting.md\n    每周例会安排在星期三", result)
	}
}

// BenchmarkMemoryRecall 包含工具参数解析、文件召回和结果格式化。
func BenchmarkMemoryRecall(b *testing.B) {
	root := b.TempDir()
	dir := filepath.Join(root, "global")
	require.NoError(b, os.Mkdir(dir, 0o700))
	for i := range 1000 {
		content := fmt.Sprintf("---\ndescription: 索引条目 %04d\n---\n索引验收 %s", i, strings.Repeat("检查文档召回", 50))
		if i == 999 {
			content += " 迁移PostgreSQL记录"
		}
		require.NoError(b, os.WriteFile(filepath.Join(dir, fmt.Sprintf("note-%04d.md", i)), []byte(content), 0o600))
	}
	files := tools.NewFileMemoryStore(root, 20)
	tool := tools.NewMemoryTool(files)
	_, err := files.Recall(b.Context(), "缺失主题", "global", 5, "")
	require.NoError(b, err)
	for _, scenario := range []struct {
		name, query string
		want        string
	}{{"前部密集命中", "索引验收", "note-0004.md"}, {"尾部混合命中", "迁移postgresql记录", "note-0999.md"}, {"描述命中", "索引条目 0987", "note-0987.md"}, {"未命中", "缺失主题", "无相关记忆"}} {
		b.Run(scenario.name, func(b *testing.B) {
			args := fmt.Sprintf(`{"action":"recall","scope":"global","query":%q,"limit":5}`, scenario.query)
			times := make([]time.Duration, b.N)
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				start := time.Now()
				result, err := tool.Call(b.Context(), args, nil)
				times[i] = time.Since(start)
				if err != nil || !strings.Contains(result, scenario.want) {
					b.Fatalf("召回不符 %q, %v", result, err)
				}
			}
			b.StopTimer()
			slices.Sort(times)
			b.ReportMetric(float64(times[(len(times)*95+99)/100-1].Microseconds()), "p95_us")
		})
	}
}

// --- Forget ---

func TestMemoryStore_ForgetMarksDisabled(t *testing.T) {
	store, dir := newMemoryStore(t)
	ctx := context.Background()

	store.Remember(ctx, "待遗忘的记忆", "global", "to-forget", 3, "")
	err := store.Forget(ctx, "global", "to-forget", "")
	if err != nil {
		t.Fatalf("Forget 失败: %v", err)
	}

	data, _ := os.ReadFile(filepath.Join(dir, "memory/global/to-forget.md"))
	if !strings.Contains(string(data), "status: disabled") {
		t.Errorf("记忆应标记为 disabled，得到:\n%s", string(data))
	}
}

func TestMemoryStore_ForgetIdempotent(t *testing.T) {
	store, _ := newMemoryStore(t)
	ctx := context.Background()

	store.Remember(ctx, "记忆", "global", "key", 5, "")
	store.Forget(ctx, "global", "key", "")

	// 二次 forget 不应报错
	err := store.Forget(ctx, "global", "key", "")
	if err != nil {
		t.Errorf("二次 forget 应幂等不报错，得到: %v", err)
	}
}

// --- Update ---

func TestMemoryStore_UpdateOverwrites(t *testing.T) {
	store, dir := newMemoryStore(t)
	ctx := context.Background()

	store.Remember(ctx, "旧内容", "global", "update-test", 5, "")
	err := store.Update(ctx, "global", "update-test", "新内容：已更新", "")
	if err != nil {
		t.Fatalf("Update 失败: %v", err)
	}

	data, _ := os.ReadFile(filepath.Join(dir, "memory/global/update-test.md"))
	content := string(data)
	if strings.Contains(content, "旧内容") {
		t.Errorf("旧内容应被覆盖，得到:\n%s", content)
	}
	if !strings.Contains(content, "新内容：已更新") {
		t.Errorf("应含新内容，得到:\n%s", content)
	}
}

func TestMemoryStore_UpdateNonExistentFails(t *testing.T) {
	store, _ := newMemoryStore(t)
	ctx := context.Background()

	err := store.Update(ctx, "global", "nonexistent", "text", "")
	if err == nil {
		t.Fatal("更新不存在的记忆应报错")
	}
}

// --- List ---

func TestMemoryStore_ListGlobal(t *testing.T) {
	store, _ := newMemoryStore(t)
	ctx := context.Background()

	store.Remember(ctx, "记忆 A", "global", "key-a", 5, "")
	store.Remember(ctx, "记忆 B", "global", "key-b", 5, "")

	items, err := store.List(ctx, "global", "")
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("应列出 2 条记忆，得到 %d", len(items))
	}
	// 按 key 排序
	if items[0].Key != "key-a" {
		t.Errorf("首条应为 key-a，得到 %s", items[0].Key)
	}
}

func TestMemoryStore_ListEmptyScope(t *testing.T) {
	store, _ := newMemoryStore(t)
	ctx := context.Background()

	items, err := store.List(ctx, "global", "")
	if err != nil {
		t.Fatalf("List 空应不报错: %v", err)
	}
	if len(items) != 0 {
		t.Errorf("空 scope 应返回 0 条，得到 %d", len(items))
	}
}

// --- ListSessionEntries ---

func TestMemoryStore_ListSessionEntries(t *testing.T) {
	store, _ := newMemoryStore(t)
	ctx := context.Background()

	store.Remember(ctx, "诊断过程", "session", "diag-1", 5, "sess-42")
	store.Remember(ctx, "检查了 vacuum 状态", "session", "vacuum-check", 5, "sess-42")

	entries, err := store.ListSessionEntries(ctx, "sess-42")
	if err != nil {
		t.Fatalf("ListSessionEntries 失败: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("应返回 2 条会话记忆，得到 %d", len(entries))
	}
	// 验证含正文（不仅仅是 key/description）
	hasContent := false
	for _, e := range entries {
		if strings.Contains(e.Content, "vacuum") {
			hasContent = true
		}
	}
	if !hasContent {
		t.Error("ListSessionEntries 应返回正文内容，而非仅标题")
	}
}

// --- MEMORY.md 索引上限 ---

func TestMemoryStore_MemoryIndexMaxLines(t *testing.T) {
	dir := t.TempDir()
	store := tools.NewFileMemoryStore(dir, 5) // 极小上限
	ctx := context.Background()

	// 写入超出上限的条目
	for i := 0; i < 10; i++ {
		store.Remember(ctx, "记忆内容", "global", "key-"+string(rune('a'+i)), 1, "")
	}

	idx, _ := os.ReadFile(filepath.Join(dir, "memory/global/MEMORY.md"))
	lines := strings.Split(string(idx), "\n")
	// MEMORY.md 应被截断（header + 空行 + entries ≤ maxLines）
	if len(lines) > 7 {
		t.Errorf("MEMORY.md 应截断到 %d 行以内，得到 %d 行", 7, len(lines))
	}
}
