// Package rag 实现自建 RAG 检索引擎。
//
// rerank.go 实现 cross-encoder 驱动的候选文档重排序。对应适配层 adapter/rerank_client.go。
package rag

import (
	"context"
	"fmt"
	"math"

	"cognik/internal/infra/adapter"
)

// Rerank 使用 cross-encoder 对候选文档按与 query 的相关性重新排序。
// 单个候选也可评分。服务不可用或请求不适用时保留召回顺序和未评分状态。
func Rerank(ctx context.Context, reranker adapter.Reranker, query string, candidates []RetrievalResult) ([]RetrievalResult, error) {
	if len(candidates) == 0 || reranker == nil {
		return candidates, nil
	}

	passages := make([]adapter.RerankPassage, len(candidates))
	for i, c := range candidates {
		passages[i] = adapter.RerankPassage{ID: i, Text: c.Content}
	}

	result, err := reranker.Rerank(ctx, query, passages)
	if err != nil {
		return candidates, fmt.Errorf("重排序失败: %w", err)
	}

	if result == nil {
		return candidates, nil
	}

	if len(result.Order) != len(candidates) || len(result.Scores) != len(candidates) {
		return candidates, fmt.Errorf("重排序返回的候选或分数数量不完整")
	}

	// 精排分数必须逐一对应召回候选，避免缺失分数被当成相关性零分。
	reranked := make([]RetrievalResult, 0, len(candidates))
	seen := make([]bool, len(candidates))
	for i, idx := range result.Order {
		score := result.Scores[i]
		if idx < 0 || idx >= len(candidates) || seen[idx] || math.IsNaN(score) || score < 0 || score > 1 ||
			(i > 0 && score > result.Scores[i-1]) {
			return candidates, fmt.Errorf("重排序返回无效的候选索引、分数或顺序")
		}
		seen[idx] = true
		candidate := candidates[idx]
		candidate.RerankScore = &score
		reranked = append(reranked, candidate)
	}

	return reranked, nil
}
