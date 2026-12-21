package agent

import (
	"cognik/internal/agent/llm"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestCompactRepeatedArticles(t *testing.T) {
	body := strings.Repeat("资料保留三个月。", 10)
	first := "[1] ranking_score=0.800\n    source: kb_id=2 article_id=7\n    # 归档\n\n" + body + "\n    coverage=full_article" + CompleteSnapshotNote
	second := strings.Replace(first, "0.800", "0.500", 1)
	call := func(id string) *llm.Message {
		return llm.AssistantMessage("", []llm.ToolCall{{ID: id, Function: llm.FunctionCall{Name: "kb", Arguments: `{"action":"search"}`}}})
	}
	msgs := []*llm.Message{llm.UserMessage("归档"), call("a"), llm.ToolMessage(first, "a"), call("b"), llm.ToolMessage(second, "b")}
	input := compactRepeatedArticles(msgs)
	require.NotContains(t, input[2].Content, body)
	require.Contains(t, input[2].Content, "0.800")
	require.Equal(t, second, input[4].Content)
	require.Equal(t, first, msgs[2].Content)
	for _, other := range []string{strings.Replace(second, "三个月", "五个月", 1), strings.Replace(second, "kb_id=2", "kb_id=3", 1), strings.TrimSuffix(second, CompleteSnapshotNote)} {
		msgs[4] = llm.ToolMessage(other, "b")
		require.Equal(t, first, compactRepeatedArticles(msgs)[2].Content)
	}
	msgs[4] = llm.ToolMessage(second, "b")
	msgs = append(msgs[:3:3], llm.UserMessage("再次核对"), msgs[3], msgs[4])
	require.Equal(t, first, compactRepeatedArticles(msgs)[2].Content)
}
