// agent/llm/client.go：OpenAI 兼容 ChatModel——net/http 直连 /v1/chat/completions。
// Generate（非流式）/Stream（SSE 流式）；工具描述通过 ToOpenAITools 透明转成 tools 字段传入请求；
// 流式 tool_calls delta 按 Index 累积 Arguments。
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ChatModelConfig ChatModel 配置（OpenAI 兼容端点）。
type ChatModelConfig struct {
	APIKey  string // API Key（llama.cpp 可空）
	Model   string // 模型名
	BaseURL string // 如 http://localhost:8081/v1（不含 /chat/completions）
	Timeout time.Duration
}

// ChatModel OpenAI 兼容 LLM 客户端。
type ChatModel struct {
	httpClient      *http.Client
	apiKey          string
	model           string
	baseURL         string // 不含尾部 /
	reasoningEffort string
	thinking        *thinkingOptions
}

// WithLowReasoning 为有时限的调用启用 DeepSeek Flash 官方端点支持的低推理档。
func (m *ChatModel) WithLowReasoning() *ChatModel {
	endpoint, err := url.Parse(m.baseURL)
	if err != nil || endpoint.Scheme != "https" || !strings.EqualFold(endpoint.Hostname(), "api.deepseek.com") ||
		m.model != "deepseek-flash" {
		return m
	}
	profile := *m
	profile.reasoningEffort = "low"
	return &profile
}

// ForSummary 仅为已验证的摘要端点调整推理开销。网关协议不同，不能只按模型名发送扩展字段。
func (m *ChatModel) ForSummary() *ChatModel {
	if m.model != "glm-5.2" && m.model != "volcengine/deepseek-v4.1-flash" {
		return m.WithLowReasoning()
	}
	return m.withGatewayThinkingDisabled()
}

// ForDocumentReview 仅对已验证的网关模型调整逐段复核，起草与问答沿用原配置。
func (m *ChatModel) ForDocumentReview() *ChatModel {
	if m.model != "volcengine/deepseek-v4.1-flash" {
		return m.WithLowReasoning()
	}
	return m.withGatewayThinkingDisabled()
}

func (m *ChatModel) withGatewayThinkingDisabled() *ChatModel {
	endpoint, err := url.Parse(m.baseURL)
	if err != nil || endpoint.Scheme != "https" || !strings.HasSuffix(strings.ToLower(endpoint.Hostname()), ".apigateway-cn-beijing.volceapi.com") {
		return m
	}
	profile := *m
	profile.thinking = &thinkingOptions{Type: "disabled"}
	return &profile
}

// CompletionStatusError 保留上游状态码，调用方可据此分类失败。
type CompletionStatusError struct {
	StatusCode int
	detail     string
}

func (e *CompletionStatusError) Error() string {
	return fmt.Sprintf("LLM 返回 %d: %s", e.StatusCode, e.detail)
}

// NewChatModel 构造客户端。BaseURL 去尾部 /，Timeout 默认 5min。
func NewChatModel(cfg ChatModelConfig) *ChatModel {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	return &ChatModel{
		httpClient: &http.Client{Timeout: timeout},
		apiKey:     cfg.APIKey,
		model:      cfg.Model,
		baseURL:    base,
	}
}

// requestChatCompletion 底层 HTTP 调用——stream 决定是否 SSE。
// 返回 response body（stream=true 调用方负责关闭）或非流式完整 JSON。
func (m *ChatModel) requestChatCompletion(ctx context.Context, messages []*Message, tools []OpenAITool, stream bool) (*http.Response, error) {
	reqBody := m.buildRequestBody(messages, tools, stream)
	if stream && ctx.Value(usageRecorderKey{}) != nil {
		reqBody.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("序列化请求失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+"/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if m.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+m.apiKey)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("LLM 请求失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return nil, &CompletionStatusError{StatusCode: resp.StatusCode, detail: string(raw)}
	}
	return resp, nil
}

// requestBody OpenAI Chat Completion 请求体（序列化用）。
type requestBody struct {
	Model           string           `json:"model"`
	Messages        []reqMessage     `json:"messages"`
	Tools           []OpenAITool     `json:"tools,omitempty"`
	Stream          bool             `json:"stream,omitempty"`
	StreamOptions   *streamOptions   `json:"stream_options,omitempty"`
	ReasoningEffort string           `json:"reasoning_effort,omitempty"`
	Thinking        *thinkingOptions `json:"thinking,omitempty"`
}

type thinkingOptions struct {
	Type string `json:"type"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// reqMessage 请求侧消息（按角色序列化 content/tool_calls/tool_call_id）。
type reqMessage struct {
	Role             string    `json:"role"`
	Content          string    `json:"content"`
	ToolCalls        []reqTool `json:"tool_calls,omitempty"`
	ToolCallID       string    `json:"tool_call_id,omitempty"`
	ReasoningContent string    `json:"reasoning_content,omitempty"`
}

// reqTool 请求侧 tool_call（省略 Index）。
type reqTool struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// buildRequestBody 组装请求体。
func (m *ChatModel) buildRequestBody(messages []*Message, tools []OpenAITool, stream bool) requestBody {
	msgs := make([]reqMessage, 0, len(messages))
	for _, msg := range messages {
		rm := reqMessage{
			Role:       string(msg.Role),
			Content:    msg.Content,
			ToolCallID: msg.ToolCallID,
		}
		for _, tc := range msg.ToolCalls {
			typ := tc.Type
			if typ == "" {
				typ = "function"
			}
			rm.ToolCalls = append(rm.ToolCalls, reqTool{ID: tc.ID, Type: typ, Function: tc.Function})
		}
		// 推理模型在继续同一轮工具调用时可能需要上游返回的推理上下文。
		if msg.Role == Assistant && len(rm.ToolCalls) > 0 {
			rm.ReasoningContent = msg.ReasoningContent
		}
		msgs = append(msgs, rm)
	}
	return requestBody{Model: m.model, Messages: msgs, Tools: tools, Stream: stream, ReasoningEffort: m.reasoningEffort, Thinking: m.thinking}
}

// Generate 非流式生成。供记忆提取/压缩器/crag 等 forked agent 调用。
func (m *ChatModel) Generate(ctx context.Context, messages []*Message) (*Message, error) {
	if err := reserveRequestInput(ctx, messages, nil); err != nil {
		return nil, err
	}
	var usage json.RawMessage
	defer func() { recordUsage(ctx, usage) }()
	resp, err := m.requestChatCompletion(ctx, messages, nil, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}
	var cr completionResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return nil, fmt.Errorf("解析响应失败: %w (body: %s)", err, truncate(raw, 500))
	}
	usage = cr.Usage
	if len(cr.Choices) == 0 {
		return nil, fmt.Errorf("LLM 返回无 choices (body: %s)", truncate(raw, 500))
	}
	ch := cr.Choices[0]
	if err := checkFinishReason(ch.FinishReason); err != nil {
		return nil, err
	}
	msg := &Message{
		Role:             Assistant,
		Content:          ch.Message.Content,
		ToolCalls:        fromRespToolCalls(ch.Message.ToolCalls),
		ReasoningContent: ch.Message.ReasoningContent,
	}
	return msg, nil
}

// Stream 流式生成。返回 StreamReader，调用方 Recv 逐 chunk 读取。
// tools 直接传入请求的 tools 字段，无需单独注册步骤。
func (m *ChatModel) Stream(ctx context.Context, messages []*Message, tools []OpenAITool) (*StreamReader[*Message], error) {
	if err := reserveRequestInput(ctx, messages, tools); err != nil {
		return nil, err
	}
	resp, err := m.requestChatCompletion(ctx, messages, tools, true)
	if err != nil {
		recordUsage(ctx, nil)
		return nil, err
	}
	return NewSSEStreamReader(ctx, resp.Body), nil
}

type inputReservationKey struct{}

// WithInputReservation 为当前轮次的流式和非流式调用绑定同一输入预算。
func WithInputReservation(ctx context.Context, reserve func(context.Context, []*Message, []OpenAITool) error) context.Context {
	return context.WithValue(ctx, inputReservationKey{}, reserve)
}

// reserveRequestInput 在发出请求并计入用量之前确认额度。
func reserveRequestInput(ctx context.Context, messages []*Message, tools []OpenAITool) error {
	reserve, _ := ctx.Value(inputReservationKey{}).(func(context.Context, []*Message, []OpenAITool) error)
	if reserve == nil {
		return nil
	}
	return reserve(ctx, messages, tools)
}

// SSE 流式响应类型（OpenAI Chat Completion stream）。
type completionResponse struct {
	Usage   json.RawMessage `json:"usage"`
	Model   string          `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role             string         `json:"role"`
			Content          string         `json:"content"`
			ToolCalls        []respToolCall `json:"tool_calls"`
			ReasoningContent string         `json:"reasoning_content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// streamChunk 流式 delta（单个 SSE data 块）。
type streamChunk struct {
	Usage   json.RawMessage `json:"usage"`
	Error   *struct{}       `json:"error"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string         `json:"role"`
			Content          string         `json:"content"`
			ToolCalls        []respToolCall `json:"tool_calls"`
			ReasoningContent string         `json:"reasoning_content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// TokenUsage 是供应商报告的单次调用用量。
type TokenUsage struct {
	InputTokens       int64
	OutputTokens      int64
	CachedInputTokens *int64 // nil 表示本次回执没有有效的缓存分项。
}

type reportedUsage struct {
	InputTokens  *int64 `json:"prompt_tokens"`
	OutputTokens *int64 `json:"completion_tokens"`
}

type usageRecorderKey struct{}

// WithUsageRecorder 给请求绑定用量记录器。用量缺失时回调收到 nil。
func WithUsageRecorder(ctx context.Context, record func(context.Context, *TokenUsage)) context.Context {
	return context.WithValue(ctx, usageRecorderKey{}, record)
}

// recordUsage 汇报一次调用。字段缺失或无效时保留未知状态。
func recordUsage(ctx context.Context, raw json.RawMessage) {
	record, _ := ctx.Value(usageRecorderKey{}).(func(context.Context, *TokenUsage))
	if record == nil {
		return
	}
	var usage reportedUsage
	if len(raw) == 0 || json.Unmarshal(raw, &usage) != nil || usage.InputTokens == nil || usage.OutputTokens == nil ||
		*usage.InputTokens < 0 || *usage.OutputTokens < 0 {
		record(ctx, nil)
		return
	}
	record(ctx, &TokenUsage{
		InputTokens:       *usage.InputTokens,
		OutputTokens:      *usage.OutputTokens,
		CachedInputTokens: reportedCacheHits(raw, *usage.InputTokens),
	})
}

// reportedCacheHits 支持两种 Chat Completions 回执格式，缓存字段异常时保留总用量。
func reportedCacheHits(raw json.RawMessage, inputTokens int64) *int64 {
	var usage struct {
		DeepSeekHits *int64 `json:"prompt_cache_hit_tokens"`
		Details      struct {
			CachedTokens *int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
	if json.Unmarshal(raw, &usage) != nil {
		return nil
	}
	hits := usage.Details.CachedTokens
	if hits == nil {
		hits = usage.DeepSeekHits
	}
	if hits == nil || *hits < 0 || *hits > inputTokens || (usage.DeepSeekHits != nil && *usage.DeepSeekHits != *hits) {
		return nil
	}
	return hits
}

// respToolCall OpenAI 响应侧 tool_call（Index 用于流式合并）。
type respToolCall struct {
	Index    *int         `json:"index,omitempty"`
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// fromRespToolCalls 响应 tool_call → 自建 ToolCall（非流式，直接转）。
func fromRespToolCalls(rtcs []respToolCall) []ToolCall {
	out := make([]ToolCall, 0, len(rtcs))
	for _, rtc := range rtcs {
		typ := rtc.Type
		if typ == "" {
			typ = "function"
		}
		out = append(out, ToolCall{Index: rtc.Index, ID: rtc.ID, Type: typ, Function: rtc.Function})
	}
	return out
}

// truncate 截断字节切片用于错误信息。
func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "...(truncated)"
}

// checkFinishReason 区分正常结束、工具调用和提供方主动截断。
func checkFinishReason(reason string) error {
	switch reason {
	case "", "stop", "tool_calls":
		return nil
	case "length":
		return errors.New("模型回复达到长度限制，生成未完成")
	case "content_filter":
		return errors.New("模型回复被内容过滤中断")
	case "insufficient_system_resource", "aborted":
		return errors.New("模型服务中断生成")
	default:
		return errors.New("模型返回无法识别的结束原因")
	}
}

// StreamReader 从通道读取增量和最终状态。
type StreamReader[T any] struct {
	ch     chan T
	closed chan struct{}
	stop   func()
	err    error // 由读取协程在关闭 ch 前写入。
}

// Recv 读取下一个元素，正常结束返回 io.EOF，中断时返回实际错误。
func (sr *StreamReader[T]) Recv() (T, error) {
	v, ok := <-sr.ch
	if !ok {
		var zero T
		if sr.err != nil {
			return zero, sr.err
		}
		return zero, io.EOF
	}
	return v, nil
}

// Close 关闭读取器。幂等。
func (sr *StreamReader[T]) Close() {
	sr.stop()
}

// NewSSEStreamReader 启动 goroutine 解析 SSE 流，推 Message chunks 到 channel。
// 每个 chunk 产出一条 delta *Message（content/reasoning 片段 + tool_call delta），
// 调用方用 ConcatMessages 聚合为完整消息。
func NewSSEStreamReader(ctx context.Context, body io.ReadCloser) *StreamReader[*Message] {
	sr := &StreamReader[*Message]{
		ch:     make(chan *Message, 32),
		closed: make(chan struct{}),
	}
	sr.stop = sync.OnceFunc(func() {
		close(sr.closed)
		_ = body.Close()
	})
	stopOnCancel := context.AfterFunc(ctx, sr.Close)
	go func() {
		defer close(sr.ch)
		defer sr.Close()
		defer stopOnCancel()
		var usage json.RawMessage
		defer func() { recordUsage(ctx, usage) }()
		scanner := bufio.NewScanner(body)
		// 单行可能较长（大 tool_call arguments），放宽缓冲。
		scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		finished := false
		for scanner.Scan() {
			select {
			case <-sr.closed:
				sr.err = streamClosedError(ctx)
				return
			case <-ctx.Done():
				sr.err = ctx.Err()
				return
			default:
			}
			line := scanner.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "[DONE]" {
				return
			}
			if data == "" {
				continue
			}
			var chunk streamChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				sr.err = errors.New("模型返回无效的流式数据")
				return
			}
			if len(chunk.Usage) != 0 && string(chunk.Usage) != "null" {
				usage = chunk.Usage
			}
			if sr.err != nil {
				if len(usage) != 0 {
					return
				}
				continue
			}
			if chunk.Error != nil {
				sr.err = errors.New("模型服务返回流式生成错误")
				return
			}
			if len(chunk.Choices) == 0 {
				continue
			}
			ch := chunk.Choices[0]
			if err := checkFinishReason(ch.FinishReason); err != nil {
				sr.err = err
				if ctx.Value(usageRecorderKey{}) == nil || len(usage) != 0 {
					return
				}
				// 失败结论已确定，继续读取供应商在结束帧之后发送的用量。
				continue
			}
			if ch.FinishReason != "" {
				finished = true
			}
			msg := &Message{Role: Assistant}
			if ch.Delta.Role != "" {
				msg.Role = RoleType(ch.Delta.Role)
			}
			if ch.Delta.Content != "" {
				msg.Content = ch.Delta.Content
			}
			if ch.Delta.ReasoningContent != "" {
				msg.ReasoningContent = ch.Delta.ReasoningContent
			}
			// tool_calls 输出原始 delta（含 index/id/name/arguments 片段）；
			// 跨 chunk 的 Arguments 累积由 ConcatMessages 按 Index 完成。
			for _, rtc := range ch.Delta.ToolCalls {
				idx := 0
				if rtc.Index != nil {
					idx = *rtc.Index
				}
				typ := rtc.Type
				if typ == "" {
					typ = "function"
				}
				tc := ToolCall{Index: &idx, ID: rtc.ID, Type: typ, Function: rtc.Function}
				msg.ToolCalls = append(msg.ToolCalls, tc)
			}
			select {
			case sr.ch <- msg:
			case <-sr.closed:
				sr.err = streamClosedError(ctx)
				return
			case <-ctx.Done():
				sr.err = ctx.Err()
				return
			}
		}
		if sr.err != nil {
			return
		}
		if err := ctx.Err(); err != nil {
			sr.err = err
		} else if err := scanner.Err(); err != nil {
			sr.err = fmt.Errorf("读取模型流失败: %w", err)
		} else if !finished {
			sr.err = fmt.Errorf("模型流缺少结束标记: %w", io.ErrUnexpectedEOF)
		}
	}()
	return sr
}

// streamClosedError 区分请求取消和读取方主动关闭。
func streamClosedError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return io.ErrClosedPipe
}
