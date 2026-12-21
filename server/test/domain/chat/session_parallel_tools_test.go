// Package chat_test 验证同一模型步骤的只读工具并行执行与落库。
package chat_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/store"
	"cognik/internal/domain/chat/session"

	"github.com/stretchr/testify/require"
)

type parallelReadFixture struct {
	secondFinished chan struct{}
	readsFinished  atomic.Int32
}

func (f *parallelReadFixture) Info() *llm.ToolInfo {
	return &llm.ToolInfo{Name: "fixture"}
}

func (f *parallelReadFixture) CanRetryRead(args string) bool {
	return args == `{"read":1}` || args == `{"read":2}`
}

func (f *parallelReadFixture) Call(ctx context.Context, args string, _ agent.EventSink) (string, error) {
	switch args {
	case `{"read":1}`:
		// 先提交的读取故意等后提交的读取，稳定复现串行执行的阻塞。
		wait, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		defer cancel()
		select {
		case <-f.secondFinished:
		case <-wait.Done():
			return "", fmt.Errorf("第二个读取尚未完成: %w", wait.Err())
		}
		f.readsFinished.Add(1)
		return "第一条结果", nil
	case `{"read":2}`:
		f.readsFinished.Add(1)
		close(f.secondFinished)
		return "第二条结果", nil
	default:
		if f.readsFinished.Load() != 2 {
			return "", fmt.Errorf("写入开始时读取未全部完成")
		}
		return "写入完成", nil
	}
}

func TestChatRunsAdjacentReadsInParallel(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requests := make(chan []*llm.Message, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []*llm.Message }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "无效模型请求", http.StatusBadRequest)
			return
		}
		select {
		case requests <- request.Messages:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if request.Messages[len(request.Messages)-1].Role != llm.Tool {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"read_1","type":"function","function":{"name":"fixture","arguments":"{\"read\":1}"}},{"index":1,"id":"read_2","type":"function","function":{"name":"fixture","arguments":"{\"read\":2}"}},{"index":2,"id":"write","type":"function","function":{"name":"fixture","arguments":"{}"}}]}}]}`+"\n\n")
		} else {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"回答完成"}}]}`+"\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	db, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "agent.db"))
	require.NoError(t, err)
	defer db.Close()
	thread, err := db.CreateThread(ctx, 42, "")
	require.NoError(t, err)
	registry := agent.NewToolRegistry()
	registry.Register(&parallelReadFixture{secondFinished: make(chan struct{})})
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: server.URL, Model: "fixture"})
	runner := agent.NewAgentRunner(agent.NewLoop(func() *llm.ChatModel { return model }, registry, nil, 3, 1, ""))
	runner.WithTurnLimits(10000, 3)
	service := session.NewChatService(db, runner, recoveryGateway())

	events, live, unsubscribe, err := service.StreamChat(ctx, thread.ID, "读取资料并保存", thread.UserID, "")
	require.NoError(t, err)
	defer unsubscribe()
	for evt := range live {
		events = append(events, evt)
	}
	require.NotEmpty(t, events)
	require.Equal(t, "done", events[len(events)-1].Type)
	require.Len(t, requests, 2)
	<-requests
	input := <-requests
	require.GreaterOrEqual(t, len(input), 3)
	results := input[len(input)-3:]
	for i, want := range []struct{ id, result string }{
		{"read_1", "第一条结果"}, {"read_2", "第二条结果"}, {"write", "写入完成"},
	} {
		require.Equal(t, llm.Tool, results[i].Role)
		require.Equal(t, llm.ToolMessage(want.result, want.id), results[i])
	}
	calls, err := service.ListToolCalls(ctx, thread.ID, thread.UserID, 0, 10)
	require.NoError(t, err)
	require.Len(t, calls.Items, 3)
	for _, call := range calls.Items {
		require.Equal(t, "succeeded", string(call.Status))
	}
}
