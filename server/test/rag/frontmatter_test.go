// Package rag_test 验证历史 Markdown 元数据的分隔符边界。
package rag_test

import (
	"testing"

	"cognik/internal/rag"

	"github.com/stretchr/testify/require"
)

func TestFrontmatterClosingDelimiterAtEOF(t *testing.T) {
	for _, markdown := range []string{
		"---\ntype: guide\n---",
		"---\r\ntype: guide\r\n---",
	} {
		fields, body := rag.ParseFrontmatter(markdown)
		require.Equal(t, map[string]string{"type": "guide"}, fields)
		require.Empty(t, body)
	}
}
