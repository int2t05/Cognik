// Package rag 实现自建 RAG 检索引擎。
//
// packing.go：Context Packing——token 预算内贪心填充检索结果。
// 从高分到低分依次放入，剩余 token 用截断的下一个 chunk 填充。
// 参考 typegraph.ai Context Window Assembly Strategies。
package rag

import "cognik/internal/shared/pkg/textutil"

// PackContext 在 token 预算内贪心填充检索结果。
// 从高分（已排序）到低分依次放入，剩余 token 用截断的下一个 chunk 填充。
// tokenBudget ≤ 0 时不截断（返回原列表）。
func PackContext(results []RetrievalResult, tokenBudget int) []RetrievalResult {
	if tokenBudget <= 0 || len(results) == 0 {
		return results
	}
	var packed []RetrievalResult
	for _, r := range results {
		tokens := textutil.EstimateTokens(r.Content)
		if tokens > tokenBudget {
			// 即使首条也受上限约束。其余候选留有足够空间时才补入截断片段。
			if len(packed) == 0 || tokenBudget > 100 {
				r.FullBody = false
				if tokenBudget > 1 {
					r.Content = textutil.PrefixTokens(r.Content, tokenBudget-1) + "..."
				} else {
					r.Content = textutil.PrefixTokens(r.Content, tokenBudget)
				}
				packed = append(packed, r)
			}
			break
		}
		packed = append(packed, r)
		tokenBudget -= tokens
	}
	return packed
}
