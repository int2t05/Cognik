// Package rag 实现自建 RAG 检索引擎。
//
// hybrid.go 实现 RRF（Reciprocal Rank Fusion）混合融合算法。
package rag

import (
	"slices"
	"sort"
)

// rrfK RRF 平滑常数，默认 30（RustyRAG 实证 k=20-30 优于标准 60）。
// k 值越小，排名靠前结果得分优势越大，rerank 效果越好。
var rrfK = 30

// SetRRFK 设置 RRF k 值（配置注入，运行时可调）。
func SetRRFK(k int) {
	if k > 0 {
		rrfK = k
	}
}

// HybridFuse 使用 RRF 融合向量检索和 BM25 检索结果。
// 双路排序由名次决定，单路保留原排序。
func HybridFuse(vectorResults, bm25Results []RetrievalResult, topK int) []RetrievalResult {
	if len(vectorResults) == 0 && len(bm25Results) == 0 {
		return nil
	}

	// 单路结果直接截断到 topK
	if len(vectorResults) == 0 {
		n := min(len(bm25Results), topK)
		result := make([]RetrievalResult, n)
		for i := range n {
			result[i] = bm25Results[i]
			result[i].Source = "hybrid"
		}
		return result
	}
	if len(bm25Results) == 0 {
		n := min(len(vectorResults), topK)
		result := make([]RetrievalResult, n)
		for i := range n {
			result[i] = vectorResults[i]
			result[i].Source = "hybrid"
		}
		return result
	}

	type fusedEntry struct {
		score  float64
		result RetrievalResult
	}
	fused := make(map[int64]*fusedEntry)

	for rank, r := range vectorResults {
		rrfScore := 1.0 / (float64(rrfK) + float64(rank+1))
		if entry, exists := fused[r.ChunkID]; exists {
			entry.score += rrfScore
		} else {
			fused[r.ChunkID] = &fusedEntry{
				score:  rrfScore,
				result: r,
			}
		}
	}

	for rank, r := range bm25Results {
		rrfScore := 1.0 / (float64(rrfK) + float64(rank+1))
		if entry, exists := fused[r.ChunkID]; exists {
			entry.score += rrfScore
		} else {
			fused[r.ChunkID] = &fusedEntry{
				score:  rrfScore,
				result: r,
			}
		}
	}

	sorted := make([]RetrievalResult, 0, len(fused))
	for _, entry := range fused {
		r := entry.result
		r.Score = entry.score
		r.Source = "hybrid"
		sorted = append(sorted, r)
	}

	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Score == sorted[j].Score {
			return sorted[i].ChunkID < sorted[j].ChunkID
		}
		return sorted[i].Score > sorted[j].Score
	})

	if len(sorted) > topK {
		sorted = sorted[:topK]
	}
	return sorted
}

// HybridFuseDistinct 在限制候选数前去除相同正文，保留融合排序中的首个来源。
func HybridFuseDistinct(vectorResults, bm25Results []RetrievalResult, topK int) []RetrievalResult {
	fused := HybridFuse(vectorResults, bm25Results, len(vectorResults)+len(bm25Results))
	seen := make(map[string]bool, len(fused))
	fused = slices.DeleteFunc(fused, func(item RetrievalResult) bool {
		duplicate := seen[item.Content]
		seen[item.Content] = true
		return duplicate
	})
	return fused[:min(topK, len(fused))]
}
