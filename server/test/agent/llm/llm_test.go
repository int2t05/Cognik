// Package llm_test 验证自建 LLM 传输层：SSE 流式解析 + tool_calls delta 聚合 + 工具描述转换。
// 无 mock——用真实格式的 SSE 数据（模拟 OpenAI 流），验证增量拼装正确。
package llm_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"cognik/internal/agent/llm"

	"github.com/stretchr/testify/require"
)

// 仿 OpenAI Chat Completion 流式响应——content 流 + reasoning + tool_calls 跨多块拼 Arguments。
const sseStream = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}

data: {"choices":[{"index":0,"delta":{"content":"Hello"}}]}

data: {"choices":[{"index":0,"delta":{"content":" world"}}]}

data: {"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"kb","arguments":"{\"action\":"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"search\"}"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`

// TestSSEStreamConcat 联合验证 SSE 解析（delta 输出）+ ConcatMessages（聚合）。
// reader 输出 delta，ConcatMessages 按 Index 累积 Arguments，最终得到完整消息。
func TestSSEStreamConcat(t *testing.T) {
	body := io.NopCloser(strings.NewReader(sseStream))
	sr := llm.NewSSEStreamReader(context.Background(), body)
	defer sr.Close()

	var chunks []*llm.Message
	for {
		msg, err := sr.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv err: %v", err)
		}
		chunks = append(chunks, msg)
	}

	merged, err := llm.ConcatMessages(chunks)
	if err != nil {
		t.Fatalf("ConcatMessages err: %v", err)
	}
	if merged.Content != "Hello world" {
		t.Errorf("content = %q, want %q", merged.Content, "Hello world")
	}
	if merged.ReasoningContent != "thinking" {
		t.Errorf("reasoning = %q, want %q", merged.ReasoningContent, "thinking")
	}
	if len(merged.ToolCalls) != 1 {
		t.Fatalf("tool_calls len = %d, want 1", len(merged.ToolCalls))
	}
	tc := merged.ToolCalls[0]
	if tc.ID != "call_1" || tc.Function.Name != "kb" {
		t.Errorf("tool_call id/name = %s/%s, want call_1/kb", tc.ID, tc.Function.Name)
	}
	if want := `{"action":"search"}`; tc.Function.Arguments != want {
		t.Errorf("arguments = %q, want %q", tc.Function.Arguments, want)
	}
}

// 正常结束需要标记，或兼容网关的正常结束原因加干净 EOF。
func TestSSEStreamTermination(t *testing.T) {
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"片段\"}}]}\n\n"
	for _, test := range []struct {
		name    string
		tail    string
		readErr error
		want    error
		message string
	}{
		{name: "结束标记", tail: "data: [DONE]\n\n", want: io.EOF},
		{name: "兼容网关结束原因", tail: "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n", want: io.EOF},
		{name: "直接断开", want: io.ErrUnexpectedEOF},
		{name: "收到结束原因后连接读取失败", tail: "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n", readErr: io.ErrUnexpectedEOF, want: io.ErrUnexpectedEOF},
		{name: "生成失败", tail: "data: {\"error\":{\"message\":\"provider error\"}}\n\n", message: "流式生成错误"},
		{name: "输出截断", tail: "data: {\"choices\":[{\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n", message: "长度限制"},
		{name: "损坏的增量", tail: "data: {\"choices\":\n\ndata: [DONE]\n\n", message: "无效的流式数据"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var body io.Reader = strings.NewReader(delta + test.tail)
			if test.readErr != nil {
				body = io.MultiReader(body, iotest.ErrReader(test.readErr))
			}
			reader := llm.NewSSEStreamReader(t.Context(), io.NopCloser(body))
			defer reader.Close()
			msg, err := reader.Recv()
			require.NoError(t, err)
			require.Equal(t, "片段", msg.Content)
			for err == nil {
				_, err = reader.Recv()
			}
			if test.want != nil {
				require.ErrorIs(t, err, test.want)
			} else {
				require.ErrorContains(t, err, test.message)
			}
		})
	}
}

// 网关保留连接时，结束标记仍立即结束读取。
func TestSSEStreamDoneDoesNotWaitForConnectionClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	body, provider := io.Pipe()
	defer provider.Close()
	reader := llm.NewSSEStreamReader(ctx, body)
	defer reader.Close()
	_, err := io.WriteString(provider, "data: [DONE]\n\n")
	require.NoError(t, err)
	_, err = reader.Recv()
	require.ErrorIs(t, err, io.EOF)
}

// 非流式请求也应拒绝因长度限制截断的内容。
func TestGenerateRejectsTruncatedResponse(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"片段"},"finish_reason":"length"}],"usage":{"prompt_tokens":20,"completion_tokens":5,"prompt_cache_hit_tokens":12}}`)
	}))
	defer provider.Close()
	model := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	var reported []*llm.TokenUsage
	ctx := llm.WithUsageRecorder(t.Context(), func(_ context.Context, usage *llm.TokenUsage) {
		reported = append(reported, usage)
	})
	msg, err := model.Generate(ctx, []*llm.Message{llm.UserMessage("查询")})
	require.ErrorContains(t, err, "长度限制")
	require.Nil(t, msg)
	cached := int64(12)
	require.Equal(t, []*llm.TokenUsage{{InputTokens: 20, OutputTokens: 5, CachedInputTokens: &cached}}, reported)
}

// 缓存明细异常或缺失时仍保留总用量，零命中是已报告的结果。
func TestStreamUsageCacheBreakdown(t *testing.T) {
	zero, hits := int64(0), int64(12)
	for _, test := range []struct {
		name        string
		cacheFields string
		want        *int64
	}{
		{"字段缺失", "", nil},
		{"明确零命中", `,"prompt_tokens_details":{"cached_tokens":0}`, &zero},
		{"两种字段一致", `,"prompt_tokens_details":{"cached_tokens":12},"prompt_cache_hit_tokens":12`, &hits},
		{"两种字段冲突", `,"prompt_tokens_details":{"cached_tokens":12},"prompt_cache_hit_tokens":14`, nil},
		{"命中超出输入", `,"prompt_cache_hit_tokens":21`, nil},
		{"类型无效", `,"prompt_tokens_details":{"cached_tokens":"12"}`, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			var reported []*llm.TokenUsage
			ctx := llm.WithUsageRecorder(t.Context(), func(_ context.Context, usage *llm.TokenUsage) {
				reported = append(reported, usage)
			})
			sse := `data: {"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":5` + test.cacheFields + "}}\n\ndata: [DONE]\n\n"
			reader := llm.NewSSEStreamReader(ctx, io.NopCloser(strings.NewReader(sse)))
			defer reader.Close()
			_, err := reader.Recv()
			require.ErrorIs(t, err, io.EOF)
			require.Equal(t, []*llm.TokenUsage{{InputTokens: 20, OutputTokens: 5, CachedInputTokens: test.want}}, reported)
		})
	}
}

// 模型达到长度上限后仍可能发送用量，终止帧的增量不得进入回复。
func TestTruncatedStreamKeepsFinalUsage(t *testing.T) {
	var reported []*llm.TokenUsage
	ctx := llm.WithUsageRecorder(t.Context(), func(_ context.Context, usage *llm.TokenUsage) {
		reported = append(reported, usage)
	})
	sse := `data: {"choices":[{"delta":{"content":"被截断的增量"},"finish_reason":"length"}]}

data: {"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":5,"prompt_cache_hit_tokens":12}}

data: [DONE]

`
	reader := llm.NewSSEStreamReader(ctx, io.NopCloser(strings.NewReader(sse)))
	defer reader.Close()
	msg, err := reader.Recv()
	require.ErrorContains(t, err, "长度限制")
	require.Nil(t, msg)
	cached := int64(12)
	require.Equal(t, []*llm.TokenUsage{{InputTokens: 20, OutputTokens: 5, CachedInputTokens: &cached}}, reported)
}

// TestToOpenAIToolsPreservesDesc 验证工具描述原样进入 tools 字段（透明注入）。
func TestToOpenAIToolsPreservesDesc(t *testing.T) {
	infos := []*llm.ToolInfo{
		{
			Name: "kb",
			Desc: "Knowledge base operations. action: search/get/list.",
			ParamsOneOf: llm.NewParamsOneOfByParams(map[string]*llm.ParameterInfo{
				"action": {Type: llm.String, Desc: "search/get/list", Required: true},
				"kb_id":  {Type: llm.Integer, Desc: "Target KB ID", Required: true},
			}),
		},
	}
	tools, err := llm.ToOpenAITools(infos)
	if err != nil {
		t.Fatalf("ToOpenAITools err: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("tools len = %d, want 1", len(tools))
	}
	if tools[0].Function.Name != "kb" {
		t.Errorf("name = %s, want kb", tools[0].Function.Name)
	}
	if tools[0].Function.Description != infos[0].Desc {
		t.Errorf("desc 未原样保留: got %q", tools[0].Function.Description)
	}
	params := tools[0].Function.Params
	if params["type"] != "object" {
		t.Errorf("params type = %v, want object", params["type"])
	}
	req, _ := params["required"].([]string)
	if len(req) != 2 {
		t.Errorf("required len = %d, want 2", len(req))
	}
	props, _ := params["properties"].(map[string]any)
	if _, ok := props["action"]; !ok {
		t.Error("properties 缺 action")
	}
}
