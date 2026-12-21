// Package rag_test 验证 RAG 检索优化组件（Sandwich Reorder + Context Packing）。
package rag_test

import (
	"strings"
	"testing"

	"cognik/internal/rag"

	"github.com/stretchr/testify/require"
)

// --- Sandwich Reorder ---

func TestSandwichReorder_ShortList(t *testing.T) {
	results := []rag.RetrievalResult{
		{ChunkID: 1, Score: 0.9},
		{ChunkID: 2, Score: 0.8},
	}
	reordered := rag.SandwichReorder(results)
	if len(reordered) != 2 {
		t.Errorf("2 条结果应保持 2 条，得到 %d", len(reordered))
	}
}

func TestSandwichReorder_HighAtEdges(t *testing.T) {
	results := []rag.RetrievalResult{
		{ChunkID: 1, Score: 0.9},
		{ChunkID: 2, Score: 0.8},
		{ChunkID: 3, Score: 0.7},
		{ChunkID: 4, Score: 0.6},
		{ChunkID: 5, Score: 0.5},
	}
	reordered := rag.SandwichReorder(results)
	// rank 0（最高分）应在首部
	if reordered[0].ChunkID != 1 {
		t.Errorf("首部应为最高分 chunk 1，得到 %d", reordered[0].ChunkID)
	}
	// rank 1（次高分）应在尾部
	if reordered[len(reordered)-1].ChunkID != 2 {
		t.Errorf("尾部应为次高分 chunk 2，得到 %d", reordered[len(reordered)-1].ChunkID)
	}
}

func TestSandwichReorder_Empty(t *testing.T) {
	reordered := rag.SandwichReorder(nil)
	if reordered != nil {
		t.Errorf("空输入应返回 nil，得到 %d 条", len(reordered))
	}
}

// --- Context Packing ---

func TestPackContext_NoBudget(t *testing.T) {
	results := []rag.RetrievalResult{
		{Content: "chunk1", Score: 0.9},
		{Content: "chunk2", Score: 0.8},
	}
	packed := rag.PackContext(results, 0)
	if len(packed) != 2 {
		t.Errorf("budget=0 不应截断，得到 %d 条", len(packed))
	}
}

func TestPackContext_Truncate(t *testing.T) {
	// 一个估算 token 可以保留首条结果的前四个 ASCII 字符。
	results := []rag.RetrievalResult{
		{Content: "chunk1", Score: 0.9},
		{Content: "chunk2", Score: 0.8},
		{Content: "chunk3", Score: 0.7},
	}
	packed := rag.PackContext(results, 1)
	require.Len(t, packed, 1)
	require.Equal(t, "chun", packed[0].Content)
}

func TestPackContext_Empty(t *testing.T) {
	packed := rag.PackContext(nil, 1000)
	if packed != nil {
		t.Errorf("空输入应返回 nil，得到 %d 条", len(packed))
	}
}

func TestPackContext_BudgetIncludesFirstCandidateAndTruncationMark(t *testing.T) {
	original := strings.Repeat("中", 1200)
	one := rag.PackContext([]rag.RetrievalResult{{ChunkID: 1, Content: original, FullBody: true}}, 200)
	require.Len(t, one, 1)
	require.Equal(t, strings.Repeat("中", 199)+"...", one[0].Content)
	require.EqualValues(t, 1, one[0].ChunkID)
	require.False(t, one[0].FullBody)
}

func TestPackContext_PreservesASCIIWithinRemainingTokenBudget(t *testing.T) {
	results := []rag.RetrievalResult{
		{ChunkID: 1, Content: strings.Repeat("中", 100)},
		{ChunkID: 2, Content: strings.Repeat("a", 1000)},
	}
	packed := rag.PackContext(results, 250)
	require.Len(t, packed, 2)
	require.Equal(t, results[0], packed[0])
	require.Equal(t, strings.Repeat("a", 596)+"...", packed[1].Content)
}
