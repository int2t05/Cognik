// Package adapter 提供外部服务的适配层。
package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cognik/internal/infra/metrics"
)

// =============================================================================
// 接口定义
// =============================================================================

// EmbeddingClient 定义 Embedding 生成接口（OpenAI-compatible 协议）。
type EmbeddingClient interface {
	CreateEmbeddings(ctx context.Context, req EmbeddingRequest) (*EmbeddingResponse, error)
}

// =============================================================================
// 请求/响应类型
// =============================================================================

// EmbeddingRequest embedding 请求。
type EmbeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

// EmbeddingResponse embedding 响应。
type EmbeddingResponse struct {
	Embeddings [][]float32 `json:"embeddings"`
	Dimension  int         `json:"dimension"`
	TokensUsed int         `json:"tokens_used"`
}

// =============================================================================
// 实现
// =============================================================================

// OpenAIEmbeddingClient 对接 OpenAI-compatible /v1/embeddings。
// DashScope 兼容模式需附加 encoding_format，通过 isDashScope 标记自动处理。
type OpenAIEmbeddingClient struct {
	baseURL      string
	apiKey       string
	defaultModel string
	dimension    int
	httpClient   *http.Client
	maxRetries   int
	isDashScope  bool
}

// DefaultModel 返回未指定模型时向提供方发送的模型名。
func (c *OpenAIEmbeddingClient) DefaultModel() string { return c.defaultModel }

// NewOpenAIEmbeddingClient 创建客户端实例。defaultModel 为请求未指定模型时的回退。
func NewOpenAIEmbeddingClient(baseURL, apiKey, defaultModel string, dimension int, timeout time.Duration) *OpenAIEmbeddingClient {
	var host string
	if endpoint, err := url.Parse(baseURL); err == nil {
		host = strings.ToLower(endpoint.Hostname())
	}
	return &OpenAIEmbeddingClient{
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       apiKey,
		defaultModel: defaultModel,
		dimension:    dimension,
		httpClient:   &http.Client{Timeout: timeout},
		maxRetries:   defaultMaxRetries,
		isDashScope:  (strings.Contains(host, "dashscope") || strings.HasSuffix(host, ".maas.aliyuncs.com")) && strings.HasSuffix(host, ".aliyuncs.com"),
	}
}

// MaxBatchSize 返回提供方允许的最大批次，0 表示使用调用方的上限。
func (c *OpenAIEmbeddingClient) MaxBatchSize(model string) int {
	if model == "" {
		model = c.defaultModel
	}
	if c.isDashScope && (model == "text-embedding-v3" || model == "text-embedding-v4") {
		return 10
	}
	return 0
}

// dashScopeEmbeddingsRequest DashScope 需要 encoding_format 字段才能接受数组 input。
type dashScopeEmbeddingsRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	EncodingFormat string   `json:"encoding_format"`
	Dimensions     int      `json:"dimensions,omitempty"`
}

// embeddingDataItem 单个 embedding 结果。
type embeddingDataItem struct {
	Object    string    `json:"object"`
	Index     int       `json:"index"`
	Embedding []float32 `json:"embedding"`
}

// embeddingAPIResponse 通用 embedding API 响应（OpenAI 和 DashScope 兼容模式共用）。
type embeddingAPIResponse struct {
	Data  []embeddingDataItem `json:"data"`
	Usage struct {
		TotalTokens int `json:"total_tokens"`
	} `json:"usage"`
}

// CreateEmbeddings 调用 /v1/embeddings 生成向量。
func (c *OpenAIEmbeddingClient) CreateEmbeddings(ctx context.Context, req EmbeddingRequest) (_ *EmbeddingResponse, resultErr error) {
	started := time.Now()
	defer func() { metrics.Observe(metrics.Embedding, started, resultErr) }()
	jsonBody, err := c.marshalRequest(req)
	if err != nil {
		return nil, err
	}

	respBody, err := c.doRequest(ctx, jsonBody)
	if err != nil {
		return nil, err
	}

	result, err := c.parseResponse(respBody, len(req.Input))
	if err != nil {
		return nil, err
	}
	if c.dimension > 0 && result.Dimension != c.dimension {
		return nil, fmt.Errorf("embedding 维度与配置不一致: 期望 %d, 实际 %d", c.dimension, result.Dimension)
	}
	return result, nil
}

// marshalRequest 序列化请求体，DashScope 自动附加 encoding_format。
func (c *OpenAIEmbeddingClient) marshalRequest(req EmbeddingRequest) ([]byte, error) {
	model := req.Model
	if model == "" {
		model = c.defaultModel
	}
	if c.isDashScope {
		var dimensions int
		if model == "text-embedding-v3" || model == "text-embedding-v4" {
			dimensions = c.dimension
		}
		return json.Marshal(dashScopeEmbeddingsRequest{
			Model:          model,
			Input:          req.Input,
			EncodingFormat: "float",
			Dimensions:     dimensions,
		})
	}
	return json.Marshal(struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{model, req.Input})
}

// doRequest 带重试的 POST 请求。
func (c *OpenAIEmbeddingClient) doRequest(ctx context.Context, jsonBody []byte) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			delay := retryBaseDelay * time.Duration(1<<(attempt-1))
			if delay > 8*time.Second {
				delay = 8 * time.Second
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}

		resp, err := doHTTPRequest(ctx, c.baseURL, c.apiKey, "/embeddings", jsonBody, c.httpClient)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var retryable *retryableError
		var networkErr net.Error
		if !errors.As(err, &retryable) && (!errors.As(err, &networkErr) || !networkErr.Timeout()) {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("embedding 重试 %d 次后仍失败: %w", c.maxRetries, lastErr)
}

func (c *OpenAIEmbeddingClient) parseResponse(respBody []byte, expected int) (*EmbeddingResponse, error) {
	var apiResp embeddingAPIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return nil, fmt.Errorf("解析 embedding 响应失败: %w", err)
	}

	if len(apiResp.Data) != expected {
		return nil, fmt.Errorf("embedding 向量数量不匹配: 期望 %d, 实际 %d", expected, len(apiResp.Data))
	}
	embeddings := make([][]float32, expected)
	dim := 0
	for _, d := range apiResp.Data {
		if d.Index < 0 || d.Index >= expected {
			return nil, fmt.Errorf("embedding index 越界: %d (期望 0-%d)", d.Index, expected-1)
		}
		if embeddings[d.Index] != nil {
			return nil, fmt.Errorf("embedding index 重复: %d", d.Index)
		}
		if len(d.Embedding) == 0 {
			return nil, fmt.Errorf("embedding 向量为空: index=%d", d.Index)
		}
		if dim == 0 {
			dim = len(d.Embedding)
		} else if len(d.Embedding) != dim {
			return nil, fmt.Errorf("embedding 向量维度不一致: index=%d", d.Index)
		}
		embeddings[d.Index] = d.Embedding
	}

	return &EmbeddingResponse{
		Embeddings: embeddings,
		Dimension:  dim,
		TokensUsed: apiResp.Usage.TotalTokens,
	}, nil
}
