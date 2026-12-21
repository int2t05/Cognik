// Package chat_test 验证模型只接收配置范围内的会话历史。
package chat_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/store"
	"cognik/internal/domain/chat/session"

	"github.com/stretchr/testify/require"
)

func TestChatLimitsModelHistoryWithoutDeletingMessages(t *testing.T) {
	ctx := t.Context()
	db, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "agent.db"))
	require.NoError(t, err)
	defer db.Close()
	thread, err := db.CreateThread(ctx, 42, "")
	require.NoError(t, err)
	created := time.Now().Add(-time.Hour)
	for i := range 16 {
		parts, err := store.PartsToJSON([]store.MessagePart{{Type: store.PartText, Content: fmt.Sprintf("历史 %02d", i)}})
		require.NoError(t, err)
		role := "user"
		if i%2 != 0 {
			role = "assistant"
		}
		require.NoError(t, db.SaveMessage(ctx, &store.Message{
			ThreadID: thread.ID, Role: role, Parts: parts, CreatedAt: created,
		}))
	}

	requests := make(chan []*llm.Message, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Messages []*llm.Message }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "无效模型请求", http.StatusBadRequest)
			return
		}
		select {
		case requests <- input.Messages:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"回答完成\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture", Timeout: time.Second})
	runner := agent.NewAgentRunner(agent.NewLoop(func() *llm.ChatModel { return model }, agent.NewToolRegistry(), nil, 1, 1, ""))
	ask := func(service *session.ChatService, question string) []*llm.Message {
		events, live, unsubscribe, err := service.StreamChat(ctx, thread.ID, question, thread.UserID, "session")
		require.NoError(t, err)
		defer unsubscribe()
		for event := range live {
			events = append(events, event)
		}
		require.NotEmpty(t, events)
		require.Equal(t, "done", events[len(events)-1].Type)
		require.Len(t, requests, 1)
		return <-requests
	}
	input := ask(session.NewChatService(db, runner, recoveryGateway()), "新问题")
	require.Len(t, input, 11)
	for i := range 10 {
		require.Equal(t, fmt.Sprintf("历史 %02d", i+6), input[i].Content)
	}
	require.Equal(t, "新问题", input[10].Content)

	input = ask(session.NewChatService(db, runner, recoveryGateway(), session.WithHistoryLimit(3)), "继续提问")
	require.Len(t, input, 4)
	for i, content := range []string{"历史 15", "新问题", "回答完成", "继续提问"} {
		require.Equal(t, content, input[i].Content)
	}
	messages, err := db.ListMessages(ctx, thread.ID)
	require.NoError(t, err)
	require.Len(t, messages, 20)
}
