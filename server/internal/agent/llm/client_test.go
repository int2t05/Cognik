// 验证有时限的独立调用不会改动共享模型或向其他端点发送推理档字段。
package llm

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWithLowReasoningUsesIsolatedDeepSeekProfile(t *testing.T) {
	for _, test := range []struct {
		name, endpoint, model, want string
	}{
		{"官方 Flash", "https://api.deepseek.com/v1", "deepseek-flash", "low"},
		{"本地模型", "http://localhost:8080/v1", "deepseek-flash", ""},
		{"自定义网关", "https://gateway.example.org/v1", "deepseek-flash", ""},
		{"不同型号", "https://api.deepseek.com/v1", "deepseek-chat", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			shared := NewChatModel(ChatModelConfig{BaseURL: test.endpoint, Model: test.model})
			review := shared.WithLowReasoning()
			require.Empty(t, shared.buildRequestBody(nil, nil, false).ReasoningEffort)
			require.Equal(t, test.want, review.buildRequestBody(nil, nil, false).ReasoningEffort)
			require.Same(t, shared.httpClient, review.httpClient)
		})
	}
}

// 摘要的推理设置不能污染共享问答、审核请求或同名模型的其他网关。
func TestSummaryProfileIsolation(t *testing.T) {
	const gateway = "https://fixture.apigateway-cn-beijing.volceapi.com/v1"
	for _, tc := range []struct {
		name, endpoint, model string
		disable               bool
	}{
		{"已验证网关", gateway, "glm-5.2", true},
		{"网关深度求索", gateway, "volcengine/deepseek-v4.1-flash", true},
		{"其他网关同名模型", "https://api.example.com/v1", "volcengine/deepseek-v4.1-flash", false},
		{"其他型号", gateway, "glm-5", false},
		{"本机代理", "http://localhost:8080/v1", "glm-5.2", false},
		{"其他端点", "https://api.example.com/v1", "glm-5.2", false},
		{"相似域名", "https://fakeapigateway-cn-beijing.volceapi.com", "glm-5.2", false},
		{"非加密", "http://fixture.apigateway-cn-beijing.volceapi.com", "glm-5.2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := NewChatModel(ChatModelConfig{BaseURL: tc.endpoint, Model: tc.model})
			summary := shared.ForSummary()
			require.Same(t, shared.httpClient, summary.httpClient)
			body := func(m *ChatModel) string {
				raw, err := json.Marshal(m.buildRequestBody(nil, nil, false))
				require.NoError(t, err)
				return string(raw)
			}
			if tc.disable {
				require.Contains(t, body(summary), `"thinking":{"type":"disabled"}`)
			} else {
				require.NotContains(t, body(summary), "thinking")
			}
			review := shared.ForDocumentReview()
			if tc.disable && tc.model == "volcengine/deepseek-v4.1-flash" {
				require.Contains(t, body(review), `"thinking":{"type":"disabled"}`)
			} else {
				require.NotContains(t, body(review), "thinking")
			}
			require.NotContains(t, body(shared), "thinking")
			require.NotContains(t, body(shared.WithLowReasoning()), "thinking")
		})
	}
	flash := NewChatModel(ChatModelConfig{BaseURL: "https://api.deepseek.com/v1", Model: "deepseek-flash"})
	require.Equal(t, "low", flash.ForSummary().buildRequestBody(nil, nil, false).ReasoningEffort)
}
