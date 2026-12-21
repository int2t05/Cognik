package agent

import (
	"strings"
	"testing"

	"cognik/internal/agent/llm"

	"github.com/stretchr/testify/require"
)

func TestArticleSources(t *testing.T) {
	const question = "只查工具知识库，查看版本，附上所有来源链接。"
	const refs = "\n\n## 来源\n- [1] <https://git-scm.cn/docs/git-version#usage>\n- [2] <https://example.org/a%20b?q=1&x=2>"
	const receipt = "[1] ranking_score=0.9\n    source: kb_id=1 article_id=12\n    # 查看版本\n\n运行 git --version。" + refs + "\n    coverage=full_article"
	call := llm.AssistantMessage("", []llm.ToolCall{{ID: "kb1", Function: llm.FunctionCall{Name: "kb", Arguments: `{"action":"search","kb_id":1}`}}})
	messages := []*llm.Message{llm.SystemMessage("系统"), llm.UserMessage(question), call, llm.ToolMessage(receipt, "kb1")}
	input, suffix := articleSources(messages)
	require.Equal(t, refs, suffix)
	require.NotContains(t, input[3].Content, "https://")
	require.Contains(t, input[3].Content, "git --version")
	require.Equal(t, receipt, messages[3].Content)
	require.Equal(t, "系统", messages[0].Content)
	for _, tc := range []struct{ query, want string }{
		{"只附上来源[2]的网址", "- [2] <https://example.org/a%20b?q=1&x=2>"},
		{"仅列出第1条来源链接", "- [1] <https://git-scm.cn/docs/git-version#usage>"},
		{"给出来源[3]网址", missingSource},
	} {
		selected := append([]*llm.Message(nil), messages...)
		selected[1] = llm.UserMessage("按《查看版本》说明操作，" + tc.query)
		modelInput, appendix := articleSources(selected)
		require.Equal(t, "\n\n## 指定链接\n"+tc.want, appendix)
		require.NotContains(t, modelInput[3].Content, "https://")
	}
	get := llm.AssistantMessage("", []llm.ToolCall{{ID: "kb2", Function: llm.FunctionCall{Name: "kb", Arguments: `{"action":"get","kb_id":1,"article_id":12}`}}})
	read := llm.ToolMessage("---\narticle_id: 12\n---\n\n运行 git --version。"+refs, "kb2")
	repeated := append(messages, get, read)
	input, suffix = articleSources(repeated)
	require.Equal(t, refs, suffix)
	require.NotContains(t, input[5].Content, "https://")
	require.Contains(t, read.Content, refs)
	read.Content = strings.Replace(read.Content, "git-scm.cn", "other.org", 1)
	_, suffix = articleSources(repeated)
	require.Empty(t, suffix)

	for _, tc := range []struct{ query, result string }{
		{"查看版本，不要附上所有来源链接。", receipt},
		{"《查看版本》上个月怎么规定，附上所有来源链接。", receipt},
		{"请核对《查看版本》2025年规定，附上所有来源链接。", receipt},
		{"比较《查看版本》修订前的内容，附上所有来源链接。", receipt},
		{"查看版本，附上第一个网址。", receipt},
		{"查看安装目录，附上所有来源链接。", receipt},
		{"《查看版本说明》，附上所有来源链接。", receipt},
		{"查看版本说明，附上所有来源链接。", receipt},
		{"《查看版本》和《残缺标题，附上所有来源链接。", receipt},
		{"《查看版本》和《另一篇》，附上所有来源链接。", receipt},
		{question, receipt + "\n" + receipt},
		{question, strings.Replace(receipt, "full_article", "passage", 1)},
		{question, strings.Replace(receipt, "git-scm.cn", "localhost", 1)},
		{question, strings.Replace(receipt, "git-scm.cn", "user@git-scm.cn", 1)},
		{question, strings.Replace(receipt, "## 来源", "## 来源\n附加内容", 1)},
	} {
		messages[1], messages[3] = llm.UserMessage(tc.query), llm.ToolMessage(tc.result, "kb1")
		input, suffix := articleSources(messages)
		require.Empty(t, suffix, tc.query)
		require.Equal(t, messages, input)
	}
}

func TestNamedArticleSources(t *testing.T) {
	const question = "只查制度知识库，比较《东馆》和《东馆新规》，附上全部网址。"
	entry := func(id, title, address string) string {
		return "[" + id + "] ranking_score=0.9\n    source: kb_id=1 article_id=" + id +
			"\n    # " + title + "\n\n原文" + id + "\n\n## 来源\n- [1] <https://example.org/" + address + ">\n    coverage=full_article"
	}
	first := entry("1", "东馆新规", "new")
	second := entry("2", "东馆", "east")
	other := entry("3", "西馆", "west")
	call := llm.AssistantMessage("", []llm.ToolCall{{ID: "kb1", Function: llm.FunctionCall{Name: "kb", Arguments: `{"action":"search","kb_id":1}`}}})
	messages := []*llm.Message{llm.SystemMessage("系统"), llm.UserMessage(question), call, llm.ToolMessage(first+"\n"+other+"\n"+second, "kb1")}
	input, suffix := articleSources(messages)
	require.Equal(t, "\n\n## 来源\n\n### 《东馆》\n- [1] <https://example.org/east>\n\n### 《东馆新规》\n- [1] <https://example.org/new>", suffix)
	require.Contains(t, input[3].Content, "原文1")
	require.Contains(t, input[3].Content, "原文2")
	require.NotContains(t, input[3].Content, "原文3")
	require.NotContains(t, input[3].Content, "https://example.org/west")
	require.Contains(t, messages[3].Content, "原文3")
	require.NotContains(t, input[3].Content, "https://example.org/east")
	parallel := llm.AssistantMessage("", []llm.ToolCall{
		{ID: "a", Function: llm.FunctionCall{Name: "kb", Arguments: `{"action":"get","kb_id":1,"article_id":2}`}},
		{ID: "b", Function: llm.FunctionCall{Name: "kb", Arguments: `{"action":"get","kb_id":1,"article_id":1}`}},
	})
	reads := append(messages, parallel,
		llm.ToolMessage("---\n---\n\n原文2\n\n## 来源\n- [1] <https://example.org/east>", "a"),
		llm.ToolMessage("---\n---\n\n原文1\n\n## 来源\n- [1] <https://example.org/new>", "b"))
	result, repeated := articleSources(reads)
	require.Equal(t, suffix, repeated)
	require.NotContains(t, result[5].Content+result[6].Content, "https://")
	reads[6].Content = strings.Replace(reads[6].Content, "/new", "/old", 1)
	result, repeated = articleSources(reads)
	require.Empty(t, repeated)
	require.Contains(t, result[5].Content, "/east")
	for _, invalid := range []string{
		first + "\n" + second + "\n" + entry("3", "东馆", "old"),
		first + "\n" + strings.Replace(second, "full_article", "passage", 1),
		first + "\n" + other,
		first + "\n" + second + "\n[4] ranking_score=0.5",
	} {
		messages[3] = llm.ToolMessage(invalid, "kb1")
		_, suffix = articleSources(messages)
		require.Empty(t, suffix)
	}
}

func TestDirectSourceURL(t *testing.T) {
	const receipt = "操作\n\n## 来源\n- [1] <https://example.org/a>\n- [3] <https://example.org/b#fee>"
	lookup := func(query, content string) string {
		search := llm.AssistantMessage("", []llm.ToolCall{{ID: "s", Function: llm.FunctionCall{Name: "kb", Arguments: `{"action":"search","kb_id":1,"query":"` + query + `"}`}}})
		return directSourceURL(search, llm.ToolMessage(SourceLookupReceipt(query, 1, 1, content), "s"))
	}
	const q = "《手册》来源[3]网址"
	require.Equal(t, "https://example.org/b#fee", lookup(q, receipt))
	require.Equal(t, "https://example.org/b#fee", lookup("只要《手册》第2条来源网址", receipt))
	require.Empty(t, lookup("请解释《手册》来源[3]网址", receipt))
	require.Empty(t, lookup(q, "操作片段"))
	require.Empty(t, lookup(q, strings.Replace(receipt, "- [1]", "- [3]", 1)))
	require.Empty(t, lookup(q, strings.Replace(receipt, "example.org/b", "localhost/b", 1)))
}
