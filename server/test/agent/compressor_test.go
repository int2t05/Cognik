// Package agent_test 验证 Agent 上下文压缩器（Compressor）的核心行为。
package agent_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"

	"github.com/stretchr/testify/require"
)

// newCompressor 创建测试用压缩器。
func newCompressor(maxTokens int, summarize agent.SummarizeFunc) *agent.Compressor {
	return agent.NewCompressor(maxTokens,
		agent.WithSummarize(summarize),
		agent.WithMaxTokens(maxTokens),
	)
}

// makeMessages 构造 N 条消息（1 条 system + N-1 条 user）。
func makeMessages(n int) []*llm.Message {
	msgs := []*llm.Message{llm.SystemMessage("你是助手")}
	for i := 1; i < n; i++ {
		msgs = append(msgs, llm.UserMessage(strings.Repeat("内容", 10)))
	}
	return msgs
}

// --- HeadAndTail ---

func TestCompressor_HeadAndTailShortMessages(t *testing.T) {
	c := newCompressor(100000, nil)
	msgs := makeMessages(5) // 5 条消息，不超 recentKeep
	result := c.NewTurn().Compress(context.Background(), msgs)
	if len(result) != len(msgs) {
		t.Errorf("短消息不应压缩，得到 %d 条（原 %d）", len(result), len(msgs))
	}
}

func TestCompressor_HeadAndTailLongMessages(t *testing.T) {
	c := newCompressor(100000, nil)
	msgs := makeMessages(30) // 超过 recentKeep(10)
	result := c.NewTurn().Compress(context.Background(), msgs)

	// 系统消息应保留
	if result[0].Role != llm.System {
		t.Error("系统消息应保留在开头")
	}
	// 消息数不变（HeadAndTail 无损，只截断 tool_result 内容）
	if len(result) != len(msgs) {
		t.Errorf("HeadAndTail 无损，消息数应不变，得到 %d（原 %d）", len(result), len(msgs))
	}
}

func TestCompressor_HeadAndTailTruncatesToolResults(t *testing.T) {
	c := newCompressor(100000, nil)
	// 构造 15 条消息，中间含 tool_result
	msgs := []*llm.Message{
		llm.SystemMessage("系统提示"),
		llm.UserMessage("用户问题1"),
		llm.AssistantMessage("助手回答1", nil),
		llm.ToolMessage("很长的工具结果"+strings.Repeat("x", 300), "tc-1"),
		llm.UserMessage("用户问题2"),
		llm.AssistantMessage("助手回答2", nil),
		llm.ToolMessage("另一个长结果"+strings.Repeat("y", 300), "tc-2"),
		llm.UserMessage("用户问题3"),
		llm.AssistantMessage("助手回答3", nil),
		llm.ToolMessage("第三个工具结果"+strings.Repeat("z", 300), "tc-3"),
		llm.UserMessage("用户问题4"),
		llm.AssistantMessage("助手回答4", nil),
		llm.UserMessage("用户问题5"),
		llm.AssistantMessage("助手回答5", nil),
		llm.UserMessage("用户问题6"),
	}
	result := c.NewTurn().Compress(context.Background(), msgs)

	// 验证中间 tool_result 被截断
	truncatedFound := false
	for _, m := range result {
		if m.Role == llm.Tool && strings.Contains(m.Content, "已压缩") {
			truncatedFound = true
			break
		}
	}
	if !truncatedFound {
		t.Error("中间 tool_result 应被截断为带 [已压缩] 标记")
	}

	// 最近窗口的 tool_result 不应被截断
	lastTool := result[len(result)-1]
	for i := len(result) - 1; i >= 0; i-- {
		if result[i].Role == llm.Tool {
			lastTool = result[i]
			break
		}
	}
	if strings.Contains(lastTool.Content, "已压缩") {
		t.Error("最近窗口的 tool_result 不应被截断")
	}
}

// --- 去重清理 ---

func TestCompressor_DedupToolResults(t *testing.T) {
	c := newCompressor(30, nil) // 极小 maxTokens 触发 >70%

	dupContent := "重复的工具结果内容"
	msgs := []*llm.Message{
		llm.SystemMessage("系统"),
		llm.AssistantMessage("回答", nil),
		llm.ToolMessage(dupContent, "tc-1"),
		llm.UserMessage("问题2"),
		llm.AssistantMessage("回答2", nil),
		llm.ToolMessage(dupContent, "tc-2"), // 重复
	}
	result := c.NewTurn().Compress(context.Background(), msgs)

	// 第二个重复 tool_result 应被替换为 "[重复内容已省略]"
	dupFound := false
	for _, m := range result {
		if m.Role == llm.Tool && m.Content == "[重复内容已省略]" {
			dupFound = true
		}
	}
	if !dupFound {
		t.Error("重复 tool_result 应被替换为 [重复内容已省略]")
	}
}

// --- Autocompact ---

func TestCompressor_Autocompact(t *testing.T) {
	summarizeCalled := false
	summarize := func(ctx context.Context, msgs []*llm.Message) (string, error) {
		summarizeCalled = true
		return "对话历史摘要：用户询问了 PG CPU 排障", nil
	}
	c := newCompressor(100, summarize) // 极小 maxTokens 触发 >85%

	msgs := makeMessages(20)
	result := c.NewTurn().Compress(context.Background(), msgs)

	if !summarizeCalled {
		t.Error("autocompact 应被触发调用 summarize")
	}
	// 应含摘要 system 消息
	hasSummary := false
	for _, m := range result {
		if m.Role == llm.System && strings.Contains(m.Content, "对话历史摘要") {
			hasSummary = true
		}
	}
	if !hasSummary {
		t.Error("压缩后应含对话历史摘要 system 消息")
	}
	// 结果应比原始消息少（早期消息被摘要替换）
	if len(result) >= len(msgs) {
		t.Errorf("autocompact 应减少消息数，得到 %d（原 %d）", len(result), len(msgs))
	}
}

func TestCompressor_AutocompactNoSummarize(t *testing.T) {
	c := newCompressor(100, nil) // 无 summarize 函数
	msgs := makeMessages(20)
	result := c.NewTurn().Compress(context.Background(), msgs)
	// 无 summarize 时 autocompact 跳过，不报错
	if result == nil {
		t.Error("无 summarize 时应返回消息不报错")
	}
}

func TestCompressor_SummaryFailuresStayInTheirTurn(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"继续回答\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	var calls int
	compressor := newCompressor(100, func(context.Context, []*llm.Message) (string, error) {
		calls++
		if calls <= 3 {
			return "", errors.New("摘要服务暂不可用")
		}
		return "已恢复摘要", nil
	})
	loop := agent.NewLoop(func() *llm.ChatModel { return model }, agent.NewToolRegistry(), nil, 1, 1, "", agent.WithCompressor(compressor))
	for range 4 {
		answer, err := loop.Run(t.Context(), makeMessages(20), func(agent.AgentEvent) {})
		require.NoError(t, err)
		require.Equal(t, "继续回答", answer)
	}
	require.Equal(t, 4, calls, "前几轮摘要失败后，新一轮仍应尝试摘要")
}

func TestCompressor_TimeoutKeepsContextAndStopsRetriesWithinTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		const limit = 50 * time.Millisecond
		compressor := agent.NewCompressor(100, agent.WithSummaryTimeout(limit),
			agent.WithSummarize(func(ctx context.Context, _ []*llm.Message) (string, error) {
				calls++
				<-ctx.Done()
				return "", ctx.Err()
			}),
		)
		turn := compressor.NewTurn()
		msgs := makeMessages(20)
		expected := newCompressor(100, nil).NewTurn().Compress(t.Context(), msgs)
		start := time.Now()
		for range 4 {
			require.Equal(t, expected, turn.Compress(t.Context(), msgs))
		}
		require.Equal(t, 1, calls)
		require.Equal(t, limit, time.Since(start))
	})
}

// --- tokenRatio ---

func TestCompressor_TokenRatio(t *testing.T) {
	c := newCompressor(1000, nil)
	msgs := []*llm.Message{
		llm.SystemMessage(strings.Repeat("a", 500)), // ~125 tokens
		llm.UserMessage(strings.Repeat("中", 300)),   // ~300 tokens
	}
	// 总 token 约 425，maxTokens=1000，ratio ≈ 0.425
	require.Equal(t, 0.425, c.TokenRatio(msgs))
}

func TestCompressor_TruncatesOnlyAtUTF8Boundary(t *testing.T) {
	c := newCompressor(100000, nil)
	tool := llm.ToolMessage(strings.Repeat("汉", 900), "tool_1")
	result := c.NewTurn().Compress(t.Context(), []*llm.Message{tool})
	require.Len(t, result, 1)
	require.True(t, utf8.ValidString(result[0].Content))
	require.Equal(t, "tool_1", result[0].ToolCallID)
	require.True(t, strings.HasPrefix(result[0].Content, strings.Repeat("汉", 666)+"\n"))
}

// toolGroup 构造一次模型派发及其两条回执。
func toolGroup() []*llm.Message {
	return []*llm.Message{
		llm.AssistantMessage("", []llm.ToolCall{
			{ID: "fetch", Function: llm.FunctionCall{Name: "web_fetch"}},
			{ID: "kb", Function: llm.FunctionCall{Name: "kb"}},
		}),
		llm.ToolMessage(strings.Repeat("a", 300), "fetch"),
		llm.ToolMessage(strings.Repeat("b", 300), "kb"),
	}
}

func TestCompressor_SnipRetainsWholeToolGroup(t *testing.T) {
	messages := []*llm.Message{llm.SystemMessage("系统"), llm.UserMessage("旧问题"), llm.UserMessage("查询资料")}
	messages = append(messages, toolGroup()...)
	messages = append(messages, makeMessages(13)[1:]...)
	result := newCompressor(100, nil).NewTurn().Compress(t.Context(), messages)
	require.Less(t, len(result), len(messages))
	require.Equal(t, "查询资料", result[1].Content)
	require.Equal(t, llm.Assistant, result[2].Role)
	require.Equal(t, "fetch", result[3].ToolCallID)
	require.Equal(t, "kb", result[4].ToolCallID)
}

func TestCompressor_SummaryKeepsToolGroupWithRecentHistory(t *testing.T) {
	messages := makeMessages(4)
	messages = append(messages, toolGroup()...)
	messages = append(messages, makeMessages(9)[1:]...)
	var summaryInput []*llm.Message
	c := newCompressor(100, func(_ context.Context, input []*llm.Message) (string, error) {
		summaryInput = input
		return "摘要", nil
	})
	result := c.NewTurn().Compress(t.Context(), messages)
	require.NotEmpty(t, summaryInput)
	require.Equal(t, llm.User, summaryInput[len(summaryInput)-1].Role)
	require.Equal(t, llm.Assistant, result[2].Role)
	require.Equal(t, "fetch", result[3].ToolCallID)
	require.Equal(t, "kb", result[4].ToolCallID)
}

func TestCompressor_MicrocompactUsesPairedToolName(t *testing.T) {
	messages := makeMessages(2)
	messages = append(messages, toolGroup()...)
	messages = append(messages, makeMessages(13)[1:]...)
	result := newCompressor(10000, nil).NewTurn().Compress(t.Context(), messages)
	require.Equal(t, "[旧工具结果已清理]", result[3].Content)
	require.Contains(t, result[4].Content, "已压缩")
}

// --- 空消息 ---

func TestCompressor_EmptyMessages(t *testing.T) {
	c := newCompressor(1000, nil)
	result := c.NewTurn().Compress(context.Background(), nil)
	if result != nil {
		t.Errorf("空消息应返回 nil，得到 %d 条", len(result))
	}
}

// TestCompressor_SummaryIncludesSnippedIntent 核对裁剪前的首轮约束会进入摘要输入。
func TestCompressor_SummaryIncludesSnippedIntent(t *testing.T) {
	msgs := makeMessages(24)
	msgs[1] = llm.UserMessage("只处理东馆展品")
	var input []*llm.Message
	c := newCompressor(100, func(_ context.Context, early []*llm.Message) (string, error) {
		input = early
		return "东馆", nil
	})
	got := c.NewTurn().Compress(t.Context(), msgs)
	require.Equal(t, msgs[1:14], input)
	require.Equal(t, msgs[14:], got[2:])
}

// 即使模型省略场馆，开场用户约束也应保留原角色，后续变更位于摘要或最近窗口。
func TestCompressor_SummaryPreservesOpeningRequest(t *testing.T) {
	msgs := makeMessages(25)
	msgs[1] = llm.UserMessage("这次在东馆办展，展品限12件")
	msgs[2] = llm.AssistantMessage("上月借期17天", nil)
	msgs[21] = llm.UserMessage("改为西馆，展品仍限12件")
	turn := newCompressor(160, func(context.Context, []*llm.Message) (string, error) {
		return "已确认展签排版", nil
	}).NewTurn()
	got := turn.Compress(t.Context(), msgs)
	require.Equal(t, msgs[:2], got[:2])
	require.Equal(t, llm.Assistant, got[2].Role)
	require.Contains(t, got[2].Content, "已确认展签排版")
	require.Equal(t, msgs[15:], got[3:])
	got = turn.Compress(t.Context(), append(got, makeMessages(13)[1:]...))
	require.Equal(t, msgs[:2], got[:2])
	require.Equal(t, llm.Assistant, got[2].Role)
}

// 开场问题超过四分之一窗口时，保留摘要和最近历史，避免重新塞回大段原文。
func TestCompressor_LargeOpeningRequestStaysSummarized(t *testing.T) {
	msgs := makeMessages(25)
	msgs[1] = llm.UserMessage(strings.Repeat("展", 41))
	msgs[2] = llm.AssistantMessage("已核对展签", nil)
	turn := newCompressor(160, func(context.Context, []*llm.Message) (string, error) {
		return "核对展签", nil
	}).NewTurn()
	got := turn.Compress(t.Context(), msgs)
	require.Equal(t, msgs[0], got[0])
	require.Contains(t, got[1].Content, "核对展签")
	require.NotContains(t, got[1].Content, msgs[1].Content)
	require.Equal(t, msgs[15:], got[2:])
}

// TestCompressor_EmptySummaryKeepsFallback 空白摘要不得覆盖可用历史。
func TestCompressor_EmptySummaryKeepsFallback(t *testing.T) {
	msgs := makeMessages(20)
	c := newCompressor(100, func(context.Context, []*llm.Message) (string, error) { return "  ", nil })
	require.Equal(t, newCompressor(100, nil).NewTurn().Compress(t.Context(), msgs), c.NewTurn().Compress(t.Context(), msgs))
}

// TestCompressor_TimeoutPreservesOpeningTurn 验证多步调用共享等待额度并保留开头问答。
func TestCompressor_TimeoutPreservesOpeningTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		msgs := makeMessages(25)
		msgs[1] = llm.UserMessage("场馆是东馆")
		msgs[2] = llm.AssistantMessage("上月借期是17天", nil)
		const limit = 50 * time.Millisecond
		var calls int
		c := agent.NewCompressor(100, agent.WithSummaryTimeout(limit), agent.WithSummarize(func(ctx context.Context, early []*llm.Message) (string, error) {
			calls++
			require.Equal(t, msgs[1:15], early)
			if calls == 1 {
				time.Sleep(20 * time.Millisecond)
				return "", errors.New("暂不可用")
			}
			<-ctx.Done()
			return "", ctx.Err()
		}))
		turn := c.NewTurn()
		start := time.Now()
		for range 4 {
			got := turn.Compress(t.Context(), msgs)
			require.Equal(t, msgs[:3], got[:3])
			require.Equal(t, msgs[15:], got[len(got)-10:])
		}
		require.Equal(t, 2, calls)
		require.Equal(t, limit, time.Since(start))
	})
}

// TestCompressor_IncrementalSummaryWaitsForWindow 避免每步重复摘要，同时允许长循环继续降量。
func TestCompressor_IncrementalSummaryWaitsForWindow(t *testing.T) {
	calls := 0
	turn := newCompressor(100, func(context.Context, []*llm.Message) (string, error) {
		calls++
		return "场馆是东馆", nil
	}).NewTurn()
	msgs := turn.Compress(t.Context(), makeMessages(25))
	require.Equal(t, 1, calls)
	msgs = turn.Compress(t.Context(), append(msgs, makeMessages(5)[1:]...))
	require.Equal(t, 1, calls)
	turn.Compress(t.Context(), append(msgs, makeMessages(12)[1:]...))
	require.Equal(t, 2, calls)
}

// TestCompressor_RepeatedRepliesKeepDistinctQuestions 核对连续重复回复不会挤掉不同的用户约束。
func TestCompressor_RepeatedRepliesKeepDistinctQuestions(t *testing.T) {
	msgs := []*llm.Message{llm.SystemMessage("规则"), llm.UserMessage("展场在东馆"), llm.AssistantMessage("上月借期17天", nil)}
	reply := strings.Repeat("展览安排", 60)
	for i := range 8 {
		msgs = append(msgs, llm.UserMessage(fmt.Sprintf("展柜%d的要求", i)), llm.AssistantMessage(reply, nil))
	}
	tail := makeMessages(11)[1:]
	msgs = append(msgs, tail...)
	c := newCompressor(1000, func(context.Context, []*llm.Message) (string, error) {
		t.Fatal("重复答复可在本地合并")
		return "", nil
	})
	got := c.NewTurn().Compress(t.Context(), msgs)
	require.Equal(t, msgs[:3], got[:3])
	require.Equal(t, tail, got[len(got)-10:])
	require.Less(t, c.TokenRatio(got), 0.85)
	require.Len(t, got, 15)
	require.Equal(t, llm.User, got[3].Role)
	for i := range 8 {
		require.Contains(t, got[3].Content, fmt.Sprintf("展柜%d的要求", i))
	}
	require.Equal(t, reply, got[4].Content)
	require.Equal(t, "展柜0的要求", msgs[3].Content)
}

// TestCompressor_ReplyBoundaries 相近回复、推理和工具调用必须保持独立。
func TestCompressor_ReplyBoundaries(t *testing.T) {
	reply := "甲。" + strings.Repeat("档案", 80)
	first := llm.AssistantMessage(reply, nil)
	for _, second := range []*llm.Message{
		llm.AssistantMessage(reply+"。", nil),
		llm.AssistantMessage("乙。"+strings.Repeat("档案", 79)+"档期", nil),
		{Role: llm.Assistant, Content: reply, ReasoningContent: "保留推理"},
		llm.AssistantMessage(reply, []llm.ToolCall{{ID: "call"}}),
	} {
		msgs := []*llm.Message{llm.SystemMessage("规则"), llm.UserMessage("甲"), first, llm.UserMessage("乙"), second}
		if len(second.ToolCalls) > 0 {
			msgs = append(msgs, llm.ToolMessage("结果", "call"))
		}
		msgs = append(msgs, makeMessages(11)[1:]...)
		got := newCompressor(650, nil).NewTurn().Compress(t.Context(), msgs)
		require.Equal(t, msgs[:5], got[:5])
	}
}

// TestCompressor_SharedReplyBody 保留逐题不同的数字和问题，只收起完全一致的正文。
func TestCompressor_SharedReplyBody(t *testing.T) {
	body := strings.Repeat("申请时需核对原始单据和负责人签字。", 12)
	msgs := []*llm.Message{llm.SystemMessage("规则")}
	for _, days := range []int{17, 23, 31, 42, 56} {
		msgs = append(msgs, llm.UserMessage(fmt.Sprintf("合同%d", days)),
			llm.AssistantMessage(fmt.Sprintf("最长%d天。", days)+body, nil))
	}
	tail := makeMessages(11)[1:]
	msgs = append(msgs, tail...)
	c := newCompressor(1000, func(context.Context, []*llm.Message) (string, error) {
		t.Fatal("共同正文可在本地折叠")
		return "", nil
	})
	got := c.NewTurn().Compress(t.Context(), msgs)
	require.Len(t, got, 13)
	require.Equal(t, llm.User, got[1].Role)
	require.Equal(t, llm.Assistant, got[2].Role)
	for i, days := range []int{17, 23, 31, 42, 56} {
		require.Contains(t, got[1].Content, fmt.Sprintf("%d. 合同%d", i+1, days))
		require.Contains(t, got[2].Content, fmt.Sprintf("%d. 最长%d天。", i+1, days))
	}
	require.Equal(t, 1, strings.Count(got[2].Content, body))
	require.Equal(t, tail, got[3:])
	require.Equal(t, "最长17天。"+body, msgs[2].Content)
}
