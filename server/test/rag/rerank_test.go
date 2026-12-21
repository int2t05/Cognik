package rag_test

import (
	"context"
	"testing"

	"cognik/internal/infra/adapter"
	"cognik/internal/rag"

	"github.com/stretchr/testify/require"
)

// 固定响应隔离重排模型，验证候选分数是否能进入充分性评估。
type fixedReranker struct {
	result *adapter.RerankResult
}

func (r fixedReranker) Rerank(context.Context, string, []adapter.RerankPassage) (*adapter.RerankResult, error) {
	return r.result, nil
}

func TestRerankSufficiencyRequiresModelScore(t *testing.T) {
	candidates := []rag.RetrievalResult{{ChunkID: 1, Content: "候选一", Score: 12}}
	evaluator := rag.NewThresholdEvaluator(0.4, 0.7)
	tests := []struct {
		name     string
		reranker adapter.Reranker
		level    rag.VerdictLevel
		score    *float64
		wantErr  bool
	}{
		{name: "重排关闭", level: rag.VerdictAmbiguous},
		{name: "服务不可用", reranker: fixedReranker{}, level: rag.VerdictAmbiguous},
		{name: "超范围分数", reranker: fixedReranker{&adapter.RerankResult{Order: []int{0}, Scores: []float64{1.2}}}, level: rag.VerdictAmbiguous, wantErr: true},
		{name: "真实零分", reranker: fixedReranker{&adapter.RerankResult{Order: []int{0}, Scores: []float64{0}}}, level: rag.VerdictWeak, score: new(0.0)},
		{name: "单候选获得实际评分", reranker: fixedReranker{&adapter.RerankResult{Order: []int{0}, Scores: []float64{0.83}}}, level: rag.VerdictStrong, score: new(0.83)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := rag.Rerank(t.Context(), tt.reranker, "查询", candidates)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, got, 1)
			require.Equal(t, candidates[0].Score, got[0].Score)
			verdict, err := evaluator.Evaluate(t.Context(), "查询", got)
			require.NoError(t, err)
			require.Equal(t, tt.level, verdict.Level)
			require.Equal(t, tt.score, verdict.RerankScore)
		})
	}
}
