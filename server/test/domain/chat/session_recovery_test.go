// Package chat_test 验证恢复使用 SQLite 中的回复快照。
package chat_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/store"
	"cognik/internal/agent/tools"
	"cognik/internal/domain/chat/session"
	"cognik/internal/infra/runtime"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 完成的问答在 SQLite 重开后仍可处理，过期租约和失败任务可再次领用。
func TestTurnMemoryJobsResumeAndExtractOnlyCurrentTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const rounds = 12
	var pendingCalls, maxPending, extractionCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Messages []*llm.Message }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Messages) == 0 {
			http.Error(w, "无效请求", http.StatusBadRequest)
			return
		}
		content := input.Messages[len(input.Messages)-1].Content
		text := "回答 " + content
		if strings.HasPrefix(content, "## 用户提问\n") {
			active := pendingCalls.Add(1)
			defer pendingCalls.Add(-1)
			maxPending.Store(max(active, maxPending.Load()))
			if extractionCalls.Add(1) == 2 {
				http.Error(w, "暂时失败", http.StatusServiceUnavailable)
				return
			}
			text = strings.TrimPrefix(content, "## 用户提问\n")
			q, a, ok := strings.Cut(text, "\n\n## 助手回答\n")
			if !ok || strings.Contains(q, "\n") || a != "回答 "+q {
				http.Error(w, "提取输入必须是同一轮的问答", http.StatusBadRequest)
				return
			}
			text = "记忆 " + q
		}
		w.Header().Set("Content-Type", "text/event-stream")
		delta, _ := json.Marshal(text)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: [DONE]\n\n", delta)
	}))
	defer provider.Close()

	filename := filepath.Join(t.TempDir(), "memory.db")
	db, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	thread, err := db.CreateThread(ctx, 42, "")
	require.NoError(t, err)
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	getModel := func() *llm.ChatModel { return model }
	memoryRoot := t.TempDir()
	extractorStore := tools.NewFileMemoryStore(memoryRoot, 100)
	extractor := agent.NewExtractMemoriesAgent(extractorStore, getModel)
	runner := agent.NewAgentRunner(agent.NewLoop(getModel, agent.NewToolRegistry(), nil, 3, 1, "")).WithTurnLimits(10000, 4)
	service := session.NewChatService(db, runner, recoveryGateway(), session.WithTurnMemory(extractor.Extract))

	for i := range rounds {
		events, live, unsubscribe, err := service.StreamChat(ctx, thread.ID, fmt.Sprintf("问题 %02d", i), thread.UserID, "session")
		require.NoError(t, err)
		for evt := range live {
			events = append(events, evt)
		}
		unsubscribe()
		require.NotEmpty(t, events)
		require.Equal(t, "done", events[len(events)-1].Type)
	}
	require.Zero(t, extractionCalls.Load())
	var jobs int64
	require.NoError(t, db.DB().Model(&store.MemoryJob{}).Count(&jobs).Error)
	require.EqualValues(t, rounds, jobs)
	// 模拟上次进程已写入记忆，但还未确认队列任务就退出。
	lease, err := db.ClaimMemoryJob(ctx, time.Now().UTC(), 50*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, lease)
	sessionID := fmt.Sprint(thread.ID)
	owner := agent.WithSessionID(agent.WithUserID(ctx, thread.UserID), sessionID)
	require.NoError(t, extractor.Extract(owner, sessionID, lease.ReplyID, "问题 00", "回答 问题 00"))
	require.EqualValues(t, 1, extractionCalls.Load())
	indexPath := filepath.Join(agent.AccountMemoryRoot(memoryRoot, thread.UserID), "sessions", sessionID, "MEMORY.md")
	require.NoError(t, os.Remove(indexPath))
	require.NoError(t, extractor.Extract(owner, sessionID, lease.ReplyID, "问题 00", "回答 问题 00"))
	index, err := os.ReadFile(indexPath)
	require.NoError(t, err)
	require.Contains(t, string(index), fmt.Sprintf("turn-%d.md", lease.ReplyID))
	require.EqualValues(t, 1, extractionCalls.Load())
	require.NoError(t, db.Close())

	reopened, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	restored := session.NewChatService(reopened, nil, recoveryGateway(), session.WithTurnMemory(extractor.Extract))
	stopped := make(chan struct{})
	workCtx, stop := context.WithCancel(ctx)
	go func() {
		defer close(stopped)
		restored.RunMemoryJobs(workCtx, 15*time.Millisecond)
	}()
	defer func() { stop(); <-stopped }()
	require.Eventually(t, func() bool {
		var left int64
		return reopened.DB().Model(&store.MemoryJob{}).Count(&left).Error == nil && left == 0
	}, 10*time.Second, 30*time.Millisecond)
	require.EqualValues(t, rounds+1, extractionCalls.Load())
	require.EqualValues(t, 1, maxPending.Load())

	memories, err := extractorStore.ListSessionEntries(agent.WithUserID(ctx, thread.UserID), sessionID)
	require.NoError(t, err)
	require.Len(t, memories, rounds)
	contents := make([]string, 0, rounds)
	want := make([]string, 0, rounds)
	for i, memory := range memories {
		contents = append(contents, strings.TrimSpace(memory.Content))
		want = append(want, fmt.Sprintf("记忆 问题 %02d", i))
	}
	require.ElementsMatch(t, want, contents)
	anotherAccount, err := extractorStore.ListSessionEntries(agent.WithUserID(ctx, thread.UserID+1), sessionID)
	require.NoError(t, err)
	require.Empty(t, anotherAccount)
}

// 断流回复保留失败状态。后续调用收到真实用量时按会话汇总。
func TestTruncatedModelStreamDoesNotCompleteReplyOrRunTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.StreamOptions.IncludeUsage {
			http.Error(w, "未请求流式用量", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1) == 2 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"完整回答"}}]}`+"\n\n")
			fmt.Fprint(w, `data: {"choices":[],"usage":{"prompt_tokens":37,"completion_tokens":11,"prompt_tokens_details":{"cached_tokens":16}}}`+"\n\ndata: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"阶段性内容\"}}]}\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"cut_call","type":"function","function":{"name":"test_lookup","arguments":"{}"}}]}}]}`+"\n\n")
	}))
	defer provider.Close()
	filename := filepath.Join(t.TempDir(), "chat.db")
	db, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	thread, err := db.CreateThread(ctx, 42, "")
	require.NoError(t, err)

	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	registry := agent.NewToolRegistry()
	var calls atomic.Int32
	registry.Register(recoveryTool{calls: &calls})
	runner := agent.NewAgentRunner(agent.NewLoop(func() *llm.ChatModel { return model }, registry, nil, 3, 1, ""))
	service := session.NewChatService(db, runner, recoveryGateway())
	buffered, live, unsubscribe, err := service.StreamChat(ctx, thread.ID, "开始查询", thread.UserID, "session")
	require.NoError(t, err)
	defer unsubscribe()
	for evt := range live {
		buffered = append(buffered, evt)
	}
	require.NotEmpty(t, buffered)
	require.Equal(t, "error", buffered[len(buffered)-1].Type)
	require.Contains(t, buffered[len(buffered)-1].Error, "模型流缺少结束标记")
	require.Zero(t, calls.Load())
	messages, err := db.ListMessages(ctx, thread.ID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Equal(t, store.MessageStatusFailed, messages[1].Status)
	require.Contains(t, messages[1].Parts, "阶段性内容")
	detail, err := service.GetThreadDetail(ctx, thread.ID, thread.UserID)
	require.NoError(t, err)
	require.Equal(t, store.ModelUsage{Calls: 1}, detail.ModelUsage)

	buffered, live, unsubscribeSuccess, err := service.StreamChat(ctx, thread.ID, "再次查询", thread.UserID, "session")
	require.NoError(t, err)
	defer unsubscribeSuccess()
	for evt := range live {
		buffered = append(buffered, evt)
	}
	require.NotEmpty(t, buffered)
	require.Equal(t, "done", buffered[len(buffered)-1].Type)
	detail, err = service.GetThreadDetail(ctx, thread.ID, thread.UserID)
	require.NoError(t, err)
	want := store.ModelUsage{
		Calls: 2, ReportedCalls: 1, InputTokens: 37, OutputTokens: 11,
		CacheReportedCalls: 1, CachedInputTokens: 16, UncachedInputTokens: 21,
	}
	require.Equal(t, want, detail.ModelUsage)

	reopened, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	restoredService := session.NewChatService(reopened, nil, recoveryGateway())
	restored, err := restoredService.GetThreadDetail(ctx, thread.ID, thread.UserID)
	require.NoError(t, err)
	require.Equal(t, want, restored.ModelUsage)
	_, err = restoredService.GetThreadDetail(ctx, thread.ID, thread.UserID+1)
	require.Error(t, err)
}

// 从运行中的 SQLite 拷贝快照，覆盖父循环等待与子循环未完成时的重启。
func TestRestartRecoversSubagentWithoutRepeatingTools(t *testing.T) {
	cases := []struct {
		name              string
		afterNotification bool
		exhaustTools      bool
		childInterrupted  bool
	}{
		{name: "派发后中断"},
		{name: "完成通知后中断", afterNotification: true},
		{name: "子任务用尽共享工具额度", exhaustTools: true},
		{name: "子任务完成工具调用后中断", childInterrupted: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			dir := t.TempDir()
			original := filepath.Join(dir, "source.db")
			restored := filepath.Join(dir, "restart.db")
			initial, err := store.NewSQLiteStore(original)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, initial.Close()) })
			thread, err := initial.CreateThread(ctx, 42, "")
			require.NoError(t, err)

			var childRequests atomic.Int32
			var childContinuations atomic.Int32
			var toolCalls atomic.Int32
			var shouldBlock atomic.Bool
			shouldBlock.Store(true)
			blocked := make(chan struct{}, 1)
			release := make(chan struct{})
			var finalNotification atomic.Value
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct{ Messages []*llm.Message }
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, "无效请求", http.StatusBadRequest)
					return
				}
				last := request.Messages[len(request.Messages)-1]
				notification := strings.HasPrefix(last.Content, "<task-notification>")
				dispatchAck := last.Role == llm.Tool && last.ToolCallID == "dispatch_1"
				childContinuation := last.ToolCallID == "child_lookup"
				if childContinuation {
					childContinuations.Add(1)
				}
				pause := test.childInterrupted && childContinuation
				if !test.childInterrupted {
					pause = (test.afterNotification && notification) || (!test.afterNotification && dispatchAck)
				}
				if shouldBlock.Load() && pause {
					blocked <- struct{}{}
					<-release
					http.Error(w, "模拟进程中断", http.StatusBadGateway)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				delta := `{"content":""}`
				switch {
				case last.Content == "开始调研":
					delta = `{"tool_calls":[{"index":0,"id":"dispatch_1","type":"function","function":{"name":"dispatch_subagent","arguments":"{\"agent\":\"research\",\"task\":\"运行子任务\"}"}}]}`
				case last.Content == "运行子任务":
					childRequests.Add(1)
					delta = `{"content":"已经核实的子任务结果"}`
					if test.exhaustTools || test.childInterrupted {
						delta = `{"tool_calls":[{"index":0,"id":"child_lookup","type":"function","function":{"name":"test_lookup","arguments":"{}"}}]}`
					}
				case last.ToolCallID == "child_lookup":
					delta = `{"content":"已经核实的子任务结果"}`
				case notification:
					finalNotification.Store(last.Content)
					delta = `{"content":"父任务完成"}`
					if test.exhaustTools {
						delta = `{"tool_calls":[{"index":0,"id":"parent_lookup","type":"function","function":{"name":"test_lookup","arguments":"{}"}}]}`
					}
				}
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}]}\n\ndata: [DONE]\n\n", delta)
			}))
			defer provider.Close()
			released := false
			defer func() {
				if !released {
					close(release)
				}
			}()
			factory := agent.NewChatModelFactory()
			factory.BuildFromEnv(provider.URL, "", "fixture")
			registry := agent.NewToolRegistry()
			registry.Register(recoveryTool{calls: &toolCalls})
			registry.Register(agent.NewDispatchSubagentTool(map[string]*agent.SubAgent{
				"research": {Name: "research", Instruction: "核实任务", MaxStep: 3, Tools: []string{"test_lookup"}},
			}, factory, registry, 1))
			runner := agent.NewAgentRunner(agent.NewLoop(factory.GetModel, registry, nil, 5, 1, "")).WithTurnLimits(12000, 2)
			initialGateway := recoveryGateway()
			initialService := session.NewChatService(initial, runner, initialGateway)
			_, sourceEvents, unsubscribe, err := initialService.StreamChat(ctx, thread.ID, "开始调研", thread.UserID, "session")
			require.NoError(t, err)
			defer unsubscribe()
			select {
			case <-blocked:
			case <-ctx.Done():
				t.Fatal("未到达预期重启检查点")
			}
			db, err := gorm.Open(sqlite.Open(original), &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			defer pool.Close()
			var outcome store.TaskOutcome
			var dispatch store.TaskDispatch
			require.NoError(t, db.Take(&dispatch).Error)
			if test.childInterrupted {
				// 父任务已等待，子任务的工具结果已经提交，子模型下一次请求尚未完成。
				require.Eventually(t, func() bool {
					var checkpoint store.ModelStep
					err := db.WithContext(ctx).Where("reply_id = ? AND invocation_id = ''", dispatch.ReplyID).Take(&checkpoint).Error
					return err == nil && strings.Contains(checkpoint.PendingTasks, dispatch.TaskID)
				}, 3*time.Second, 20*time.Millisecond)
				require.ErrorIs(t, db.Take(&outcome).Error, gorm.ErrRecordNotFound)
			} else {
				require.Eventually(t, func() bool {
					return db.WithContext(ctx).Take(&outcome).Error == nil
				}, 3*time.Second, 20*time.Millisecond)
				require.Equal(t, agent.TaskDone, outcome.Status)
				require.Equal(t, "已经核实的子任务结果", outcome.Result)
			}
			require.NoError(t, db.Exec("VACUUM INTO ?", restored).Error)
			shouldBlock.Store(false)
			close(release)
			released = true
			for range sourceEvents {
			}

			reopened, err := store.NewSQLiteStore(restored)
			require.NoError(t, err)
			defer reopened.Close()
			budgetAtCrash, err := reopened.GetTurnBudget(ctx, dispatch.ReplyID)
			require.NoError(t, err)
			require.NotNil(t, budgetAtCrash)
			gateway := recoveryGateway()
			service := session.NewChatService(reopened, runner, gateway)
			require.NoError(t, service.CleanupStale(ctx))
			events, live, unsubscribe, ok := gateway.Subscribe(fmt.Sprint(thread.ID), 0)
			require.True(t, ok)
			defer unsubscribe()
			for event := range live {
				events = append(events, event)
			}
			require.NotEmpty(t, events)
			require.EqualValues(t, 1, childRequests.Load())
			require.Contains(t, finalNotification.Load(), "<task-id>"+dispatch.TaskID+"</task-id>")
			require.Contains(t, finalNotification.Load(), "已经核实的子任务结果")
			reply, err := reopened.LatestReply(ctx, thread.ID)
			require.NoError(t, err)
			trace, err := reopened.ListToolCalls(ctx, thread.ID, 0, 10)
			require.NoError(t, err)
			if test.exhaustTools {
				last := events[len(events)-1]
				require.Equal(t, "error", last.Type)
				require.Contains(t, last.Error, "工具调用上限")
				require.Equal(t, store.MessageStatusFailed, reply.Status)
				require.EqualValues(t, 1, toolCalls.Load(), "父任务无额度，因此只执行过子任务中的工具")
				require.Zero(t, budgetAtCrash.ToolsLeft)
				budgetAfterRestart, err := reopened.GetTurnBudget(ctx, reply.ID)
				require.NoError(t, err)
				require.NotNil(t, budgetAfterRestart)
				require.Zero(t, budgetAfterRestart.ToolsLeft)
				require.Less(t, budgetAfterRestart.TokensLeft, budgetAtCrash.TokensLeft)
				require.Len(t, trace, 2)
				return
			}
			require.Equal(t, "done", events[len(events)-1].Type)
			require.Equal(t, store.MessageStatusCompleted, reply.Status)
			clearedBudget, err := reopened.GetTurnBudget(ctx, reply.ID)
			require.NoError(t, err)
			require.Nil(t, clearedBudget)
			require.Equal(t, 1, strings.Count(reply.Parts, "--- result ---"))
			if test.childInterrupted {
				require.EqualValues(t, 2, childContinuations.Load())
				require.EqualValues(t, 1, toolCalls.Load())
				require.Len(t, trace, 2)
				require.Equal(t, "succeeded", trace[1].Status)
			} else {
				require.Len(t, trace, 1)
			}
			require.Equal(t, "succeeded", trace[0].Status)
		})
	}
}

type recoveryTool struct{ calls *atomic.Int32 }

func (recoveryTool) Info() *llm.ToolInfo {
	return &llm.ToolInfo{Name: "test_lookup", Desc: "测试查询"}
}

func (tool recoveryTool) Call(context.Context, string, agent.EventSink) (string, error) {
	if tool.calls != nil {
		tool.calls.Add(1)
	}
	return "工具已查到结果", nil
}

func TestStartupResumesOnlyUnfinishedToolCalls(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	filename := filepath.Join(t.TempDir(), "agent.db")
	initial, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	thread, err := initial.CreateThread(ctx, 42, "")
	require.NoError(t, err)
	reply := &store.Message{Role: "assistant", Status: store.MessageStatusGenerating, TurnID: "restart-turn", AuthSessionID: "original-session"}
	user := &store.Message{Role: "user", Parts: `[{"type":"text","content":"继续查询"}]`}
	_, err = initial.SaveTurn(ctx, thread.ID, thread.UserID, "", 10, user, reply)
	require.NoError(t, err)
	reply.LastSeq = 20
	reply.Parts = `[{"type":"text","content":"前一步。"},{"type":"text","step":1,"content":"丢弃的旧流式片段"}]`
	require.NoError(t, initial.UpdateMessage(ctx, reply))
	require.NoError(t, initial.SaveModelStep(ctx, store.ModelStep{
		ReplyID: reply.ID, Step: 1, CanResume: true, TokensLeft: -1, ToolsLeft: -1,
		Input: `[{"role":"user","content":"继续查询"},{"role":"assistant","content":"前一步。"}]`,
		Message: `{"role":"assistant","content":"查询中。","tool_calls":[
			{"id":"call_1","type":"function","function":{"name":"test_lookup","arguments":"{}"}},
			{"id":"call_2","type":"function","function":{"name":"test_lookup","arguments":"{}"}},
			{"id":"call_3","type":"function","function":{"name":"memory","arguments":"{\"action\":\"remember\",\"scope\":\"session\",\"key\":\"note\",\"text\":\"初始内容\"}"}},
			{"id":"call_4","type":"function","function":{"name":"memory","arguments":"{\"action\":\"recall\",\"scope\":\"session\",\"query\":\"后续编辑\"}"}}
		]}`,
	}))
	turnCtx := agent.WithTurnID(ctx, reply.TurnID)
	trace, err := initial.BeginToolCall(ctx, store.ToolCallTrace{
		ThreadID: thread.ID, ReplyID: reply.ID, Tool: "test_lookup",
		InvocationID: agent.ToolInvocationID(agent.WithToolInvocation(turnCtx, 1, 0)),
	})
	require.NoError(t, err)
	savedResult := "先前的工具结果"
	require.NoError(t, initial.FinishToolCall(ctx, trace, "succeeded", &savedResult))
	memoryRoot := t.TempDir()
	memorySession := fmt.Sprint(thread.ID)
	memoryCtx := agent.WithUserID(agent.WithSessionID(turnCtx, memorySession), thread.UserID)
	writeCtx := agent.WithToolInvocation(memoryCtx, 1, 2)
	memoryTrace, err := initial.BeginToolCall(ctx, store.ToolCallTrace{
		ThreadID: thread.ID, ReplyID: reply.ID, Tool: "memory", InvocationID: agent.ToolInvocationID(writeCtx),
	})
	require.NoError(t, err)
	memoryBefore := tools.NewFileMemoryStore(memoryRoot, 20)
	_, err = memoryBefore.Remember(writeCtx, "初始内容", "session", "note", 0, memorySession)
	require.NoError(t, err)
	// 模拟记忆已经提交但工具结果还未落库，此后又有一次独立编辑。
	require.NoError(t, memoryBefore.Update(memoryCtx, "session", "note", "后续编辑", memorySession))
	readInvocation := agent.ToolInvocationID(agent.WithToolInvocation(memoryCtx, 1, 3))
	readTrace, err := initial.BeginToolCall(ctx, store.ToolCallTrace{
		ThreadID: thread.ID, ReplyID: reply.ID, Tool: "memory", InvocationID: readInvocation,
	})
	require.NoError(t, err)
	charged, err := json.Marshal([]string{
		agent.ToolInvocationID(agent.WithToolInvocation(turnCtx, 1, 0)), agent.ToolInvocationID(writeCtx), readInvocation,
	})
	require.NoError(t, err)
	require.NoError(t, initial.SaveTurnBudget(ctx, store.TurnBudget{
		ReplyID: reply.ID, TokensLeft: 2000, ToolsLeft: 1, ChargedTools: string(charged),
	}))
	require.NoError(t, initial.Close())

	modelInputs := make(chan []*llm.Message, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []*llm.Message }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "请求无效", http.StatusBadRequest)
			return
		}
		select {
		case modelInputs <- request.Messages:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"续跑完成。\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	reopened, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var toolCalls atomic.Int32
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: server.URL, Model: "test"})
	registry := agent.NewToolRegistry()
	registry.Register(recoveryTool{calls: &toolCalls})
	memoryAfter := tools.NewFileMemoryStore(memoryRoot, 20)
	registry.Register(tools.NewMemoryTool(memoryAfter))
	runner := agent.NewAgentRunner(agent.NewLoop(func() *llm.ChatModel { return model }, registry, nil, 4, 1, "")).WithTurnLimits(3000, 4)
	gateway := recoveryGateway()
	service := session.NewChatService(reopened, runner, gateway, session.WithResumeAccessCheck(func(_ context.Context, userID int64, sessionID string) error {
		require.Equal(t, thread.UserID, userID)
		require.Equal(t, "original-session", sessionID)
		return nil
	}))
	require.NoError(t, service.CleanupStale(ctx))
	var messages []*llm.Message
	select {
	case messages = <-modelInputs:
	case <-ctx.Done():
		t.Fatal("续跑未进入模型调用")
	}
	require.GreaterOrEqual(t, len(messages), 4)
	require.Equal(t, savedResult, messages[len(messages)-4].Content)
	require.Equal(t, "工具已查到结果", messages[len(messages)-3].Content)
	require.Contains(t, messages[len(messages)-2].Content, "记忆已写入")
	require.Contains(t, messages[len(messages)-1].Content, "后续编辑")
	require.EqualValues(t, 1, toolCalls.Load())
	events, live, unsubscribe, ok := gateway.Subscribe(fmt.Sprint(thread.ID), 0)
	require.True(t, ok)
	defer unsubscribe()
	for evt := range live {
		events = append(events, evt)
	}
	require.NotEmpty(t, events)
	require.Equal(t, 21, events[0].Seq)
	require.Equal(t, "done", events[len(events)-1].Type)
	finished, err := reopened.GetMessage(ctx, reply.ID, thread.ID)
	require.NoError(t, err)
	require.Equal(t, store.MessageStatusCompleted, finished.Status)
	require.Contains(t, finished.Parts, "前一步。")
	require.Contains(t, finished.Parts, "续跑完成。")
	require.NotContains(t, finished.Parts, "丢弃的旧流式片段")
	history, err := reopened.ListToolCalls(ctx, thread.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, history, 4)
	require.Equal(t, memoryTrace, history[1].ID)
	require.Equal(t, "succeeded", history[1].Status)
	require.Equal(t, readTrace, history[2].ID)
	require.Equal(t, readInvocation, history[2].InvocationID)
	require.Equal(t, "succeeded", history[2].Status)
	entries, err := memoryAfter.Recall(memoryCtx, "后续编辑", "session", 1, memorySession)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestStartupPreservesUncertainToolAndRevokedSessionAsInterrupted(t *testing.T) {
	for _, reason := range []string{"工具结果未确认", "登录会话已撤销"} {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			chatStore, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "agent.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, chatStore.Close()) })
			thread, err := chatStore.CreateThread(ctx, 42, "")
			require.NoError(t, err)
			reply := &store.Message{Role: "assistant", Status: store.MessageStatusGenerating, TurnID: "interrupted-turn", AuthSessionID: "session"}
			_, err = chatStore.SaveTurn(ctx, thread.ID, thread.UserID, "", 10,
				&store.Message{Role: "user", Parts: `[{"type":"text","content":"查询"}]`}, reply)
			require.NoError(t, err)
			require.NoError(t, chatStore.SaveModelStep(ctx, store.ModelStep{
				ReplyID: reply.ID, CanResume: true, TokensLeft: 2000, ToolsLeft: 1,
				Input:   `[{"role":"user","content":"查询"}]`,
				Message: `{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"memory","arguments":"{\"action\":\"remember\",\"scope\":\"session\",\"key\":\"note\",\"text\":\"无提交凭证的写入\"}"}}]}`,
			}))
			if reason == "工具结果未确认" {
				callCtx := agent.WithToolInvocation(agent.WithTurnID(ctx, reply.TurnID), 0, 0)
				_, err := chatStore.BeginToolCall(ctx, store.ToolCallTrace{
					ThreadID: thread.ID, ReplyID: reply.ID, Tool: "memory", InvocationID: agent.ToolInvocationID(callCtx),
				})
				require.NoError(t, err)
			}
			registry := agent.NewToolRegistry()
			registry.Register(tools.NewMemoryTool(tools.NewFileMemoryStore(t.TempDir(), 20)))
			runner := agent.NewAgentRunner(agent.NewLoop(func() *llm.ChatModel { return nil }, registry, nil, 4, 1, ""))
			gateway := recoveryGateway()
			service := session.NewChatService(chatStore, runner, gateway, session.WithResumeAccessCheck(func(context.Context, int64, string) error {
				if reason == "登录会话已撤销" {
					return fmt.Errorf("登录会话已撤销")
				}
				return nil
			}))
			require.NoError(t, service.CleanupStale(ctx))
			_, _, _, started := gateway.Subscribe(fmt.Sprint(thread.ID), 0)
			require.False(t, started)
			message, err := chatStore.GetMessage(ctx, reply.ID, thread.ID)
			require.NoError(t, err)
			require.Equal(t, store.MessageStatusFailed, message.Status)
		})
	}
}

// 模型第二步失败后，真实对话已保存首步决策和工具结果。关闭再打开数据库验证持久性。
func TestInterruptedAgentPersistsModelStepAndToolOutcome(t *testing.T) {
	ctx := t.Context()
	filename := filepath.Join(t.TempDir(), "agent.db")
	chatStore, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	thread, err := chatStore.CreateThread(ctx, 42, "")
	require.NoError(t, err)
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []*llm.Message }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "请求无效", http.StatusBadRequest)
			return
		}
		if request.Messages[len(request.Messages)-1].Role == llm.Tool {
			http.Error(w, "模拟模型断开", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"test_lookup\",\"arguments\":\"{}\"}}]}}]}\n\ndata: [DONE]\n\n")
	}))
	defer modelServer.Close()
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: modelServer.URL, Model: "test"})
	registry := agent.NewToolRegistry()
	registry.Register(recoveryTool{})
	runner := agent.NewAgentRunner(agent.NewLoop(func() *llm.ChatModel { return model }, registry, nil, 4, 1, ""))
	service := session.NewChatService(chatStore, runner, recoveryGateway())
	_, live, unsubscribe, err := service.StreamChat(ctx, thread.ID, "查询结果", thread.UserID, "")
	require.NoError(t, err)
	defer unsubscribe()
	for event := range live {
		if event.Type == "error" {
			require.Contains(t, event.Error, "模拟模型断开")
		}
	}
	reply, err := chatStore.LatestReply(ctx, thread.ID)
	require.NoError(t, err)
	require.Equal(t, store.MessageStatusFailed, reply.Status)
	require.NoError(t, chatStore.Close())

	db, err := gorm.Open(sqlite.Open(filename), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	var step store.ModelStep
	require.NoError(t, db.Where("reply_id = ?", reply.ID).Take(&step).Error)
	require.Contains(t, step.Input, "查询结果")
	require.Contains(t, step.Message, "test_lookup")
	var trace store.ToolCallTrace
	require.NoError(t, db.Where("reply_id = ?", reply.ID).Take(&trace).Error)
	require.Equal(t, "succeeded", trace.Status)
	var outcome store.ToolOutcome
	require.NoError(t, db.Take(&outcome, trace.ID).Error)
	require.Equal(t, "工具已查到结果", outcome.Result)

	reopened, err := store.NewSQLiteStore(filename)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.NoError(t, reopened.DeleteThread(ctx, thread.ID, thread.UserID))
	require.ErrorIs(t, db.Where("reply_id = ?", reply.ID).Take(&step).Error, gorm.ErrRecordNotFound)
	require.ErrorIs(t, db.Take(&outcome, trace.ID).Error, gorm.ErrRecordNotFound)
}

func recoveryGateway() *runtime.Gateway[session.StreamEvent] {
	return runtime.NewGateway(func(event session.StreamEvent, seq int) session.StreamEvent {
		event.Seq = seq
		return event
	})
}

func TestRecoverInterruptedReplyAfterStoreReopens(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "agent.db")
	initial, err := store.NewSQLiteStore(file)
	require.NoError(t, err)
	thread, err := initial.CreateThread(ctx, 42, "")
	require.NoError(t, err)
	reply := &store.Message{Role: "assistant", Status: store.MessageStatusGenerating}
	_, err = initial.SaveTurn(ctx, thread.ID, thread.UserID, "问题", 10, &store.Message{Role: "user"}, reply)
	require.NoError(t, err)
	reply.Parts, err = store.PartsToJSON([]store.MessagePart{{Type: store.PartText, Content: "已保存的部分回答"}})
	require.NoError(t, err)
	reply.LastSeq = 9
	require.NoError(t, initial.UpdateMessage(ctx, reply))
	_, err = initial.BeginToolCall(ctx, store.ToolCallTrace{
		ThreadID: thread.ID, ReplyID: reply.ID, Tool: "memory", InvocationID: "synthetic-test-call",
	})
	require.NoError(t, err)
	require.NoError(t, initial.Close())

	reopened, err := store.NewSQLiteStore(file)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	service := session.NewChatService(reopened, nil, recoveryGateway())
	require.NoError(t, service.CleanupStale(ctx))
	events, live, _, err := service.ResumeStream(ctx, thread.ID, thread.UserID, reply.ID, nil)
	require.NoError(t, err)
	require.Nil(t, live)
	event := requireOneEvent(t, events)
	require.Equal(t, 9, event.Seq)
	require.Equal(t, reply.ID, event.MessageID)
	require.Equal(t, store.MessageStatusFailed, event.Snapshot.Status)
	require.NotEmpty(t, event.Snapshot.Error)
	require.Equal(t, reply.Parts, event.Snapshot.Parts)
	history, err := service.ListToolCalls(ctx, thread.ID, thread.UserID, 0, 1)
	require.NoError(t, err)
	require.Len(t, history.Items, 1)
	require.Equal(t, "interrupted", history.Items[0].Status)
	require.NotNil(t, history.Items[0].FinishedAt)
	_, _, _, err = service.ResumeStream(ctx, thread.ID, 43, reply.ID, nil)
	require.Error(t, err)
}

// 即使环形缓冲已覆盖旧事件，SQLite 快照仍可还原完整已保存前缀。
func TestResumeReplyWithWrappedStreamBuffer(t *testing.T) {
	ctx := t.Context()
	chatStore, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "agent.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, chatStore.Close()) })
	thread, err := chatStore.CreateThread(ctx, 42, "")
	require.NoError(t, err)
	reply := &store.Message{Role: "assistant", Status: store.MessageStatusGenerating}
	_, err = chatStore.SaveTurn(ctx, thread.ID, thread.UserID, "", 10, &store.Message{Role: "user"}, reply)
	require.NoError(t, err)
	reply.LastSeq = 1099
	require.NoError(t, chatStore.UpdateMessage(ctx, reply))
	gateway := recoveryGateway()
	require.NoError(t, gateway.Start("1", nil))
	for range 1102 {
		gateway.Publish("1", session.StreamEvent{Type: "token", MessageID: reply.ID})
	}
	service := session.NewChatService(chatStore, nil, gateway)
	events, live, unsubscribe, err := service.ResumeStream(ctx, thread.ID, thread.UserID, reply.ID, nil)
	require.NoError(t, err)
	defer unsubscribe()
	require.NotNil(t, live)
	require.Len(t, events, 3)
	require.Equal(t, "snapshot", events[0].Type)
	require.Equal(t, 1099, events[0].Seq)
	require.Equal(t, 1100, events[1].Seq)
	require.Equal(t, 1101, events[2].Seq)
}

func requireOneEvent(t *testing.T, events []session.StreamEvent) session.StreamEvent {
	t.Helper()
	require.Len(t, events, 1)
	require.Equal(t, "snapshot", events[0].Type)
	return events[0]
}
