// Package rag_test 验证可选充分性复核超时后沿用重排分数。
package rag_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/agent/llm"
	"cognik/internal/rag"

	"github.com/stretchr/testify/require"
)

func TestCRAGReviewFallsBackWhenProviderIsSlow(t *testing.T) {
	var calls atomic.Int32
	cancelled := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			timer := time.NewTimer(4500 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-r.Context().Done():
				close(cancelled)
				return
			case <-timer.C:
			}
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"level\":\"strong\",\"reason\":\"足够\"}"},"finish_reason":"stop"}]}`)
	}))
	defer provider.Close()
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	threshold := rag.NewThresholdEvaluator(0.4, 0.7)
	evaluator := rag.NewChainEvaluator(threshold, rag.NewLLMCRAGEvaluator(func() *llm.ChatModel { return model }), 150*time.Millisecond)

	candidates := []rag.RetrievalResult{{ChunkID: 1, Content: "保留召回证据", RerankScore: new(0.55)}}
	want, err := threshold.Evaluate(t.Context(), "查询", candidates)
	require.NoError(t, err)
	got, err := evaluator.Evaluate(t.Context(), "查询", candidates)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.EqualValues(t, 1, calls.Load())
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("复核超时后，上游请求仍未取消")
	}

	got, err = evaluator.Evaluate(t.Context(), "快速复核", candidates)
	require.NoError(t, err)
	require.Equal(t, rag.VerdictStrong, got.Level)
	require.Equal(t, "足够", got.Reason)
	require.Equal(t, candidates[0].RerankScore, got.RerankScore)

	candidates[0].RerankScore = new(0.85)
	got, err = evaluator.Evaluate(t.Context(), "查询", candidates)
	require.NoError(t, err)
	require.Equal(t, rag.VerdictStrong, got.Level)
	require.EqualValues(t, 2, calls.Load(), "充分的结果无需模型复核")
}
