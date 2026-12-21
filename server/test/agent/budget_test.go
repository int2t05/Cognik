// Package agent_test 验证知识库复核与主模型共用轮次预算。
package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/rag"

	"github.com/stretchr/testify/require"
)

type reviewBudgetTool struct{ evaluator rag.SufficiencyEvaluator }

func (reviewBudgetTool) Info() *llm.ToolInfo { return &llm.ToolInfo{Name: "review_fixture"} }

func (t reviewBudgetTool) Call(ctx context.Context, _ string, _ agent.EventSink) (string, error) {
	verdict, err := t.evaluator.Evaluate(ctx, strings.Repeat("查询", 600), []rag.RetrievalResult{
		{Content: "证据", RerankScore: new(0.55)},
	})
	return string(verdict.Level), err
}

func TestTurnInputBudgetIncludesKnowledgeReview(t *testing.T) {
	for _, sample := range []struct {
		name       string
		limit      int
		wantReview int32
		verdict    string
	}{
		{"低预算沿用阈值判断", 500, 0, "ambiguous"},
		{"余额足够时执行复核", 10000, 1, "strong"},
	} {
		t.Run(sample.name, func(t *testing.T) {
			var reviews, reservations atomic.Int32
			modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var input struct {
					Messages []*llm.Message
					Stream   bool
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Messages) == 0 {
					http.Error(w, "无效模型请求", http.StatusBadRequest)
					return
				}
				if !input.Stream {
					reviews.Add(1)
					fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"level\":\"strong\",\"reason\":\"证据足够\"}"},"finish_reason":"stop"}]}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				last := input.Messages[len(input.Messages)-1]
				if last.Role == llm.Tool {
					fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"回答完成"}}]}`+"\n\n")
				} else {
					fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"review","type":"function","function":{"name":"review_fixture","arguments":"{}"}}]}}]}`+"\n\n")
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer modelServer.Close()

			model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: modelServer.URL, Model: "fixture"})
			getModel := func() *llm.ChatModel { return model }
			registry := agent.NewToolRegistry()
			registry.Register(reviewBudgetTool{rag.NewChainEvaluator(rag.NewThresholdEvaluator(0.4, 0.7), rag.NewLLMCRAGEvaluator(getModel), 0)})
			runner := agent.NewAgentRunner(agent.NewLoop(getModel, registry, nil, 3, 1, "")).WithTurnLimits(sample.limit, 1)
			var usage atomic.Int32
			ctx := llm.WithUsageRecorder(t.Context(), func(context.Context, *llm.TokenUsage) { usage.Add(1) })
			ctx = agent.WithBudgetRecorder(ctx, func(_ context.Context, _ agent.BudgetState) error {
				reservations.Add(1)
				return nil
			})
			stream, err := runner.Stream(ctx, []*llm.Message{llm.UserMessage("查询知识库")})
			require.NoError(t, err)
			var toolResult, terminal string
			for event := range stream {
				switch event.Type {
				case agent.EventToolResult:
					toolResult = event.Content
				case agent.EventError, agent.EventDone:
					terminal = event.Type
				}
			}
			require.Equal(t, agent.EventDone, terminal)
			require.Equal(t, sample.verdict, toolResult)
			require.Equal(t, sample.wantReview, reviews.Load())
			require.Equal(t, 2+sample.wantReview, usage.Load())
			require.Equal(t, 3+sample.wantReview, reservations.Load(), "主回答、工具和获准复核均需登记预算")
		})
	}
}
