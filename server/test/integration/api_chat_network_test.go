//go:build integration

// Package integration_test 验证网络工具及深度调研返回到门户的完整路径。
package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/agent"
	agenttools "cognik/internal/agent/tools"
	"cognik/internal/infra/adapter"
	"github.com/stretchr/testify/require"
)

// networkFixture 固定后端耗时，首选服务遇到超时样本时等到预算耗尽。
type networkFixture struct {
	pair              chan struct{}
	primary           bool
	searches, fetches atomic.Int32
}

func (f *networkFixture) Name() string {
	if f.primary {
		return "primary"
	}
	return "fallback"
}

func (f *networkFixture) wait(ctx context.Context, input string) error {
	if input != strings.TrimSpace(input) {
		return fmt.Errorf("后端收到未清理的参数")
	}
	// 两个只读请求必须在任一请求返回前都已进入后端。
	if f.primary && (input == "并行" || strings.HasSuffix(input, "/parallel")) {
		select {
		case f.pair <- struct{}{}:
		case <-f.pair:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if f.primary && strings.Contains(input, "timeout") {
		<-ctx.Done()
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Millisecond):
		return nil
	}
}

func (f *networkFixture) Search(ctx context.Context, query string, _ int) ([]adapter.WebSearchResult, error) {
	f.searches.Add(1)
	if err := f.wait(ctx, query); err != nil {
		return nil, err
	}
	return []adapter.WebSearchResult{{Title: f.Name() + " 检索结果 " + query, URL: "https://example.org/archive"}}, nil
}

func (f *networkFixture) Fetch(ctx context.Context, url string) (string, adapter.FetchMeta, error) {
	f.fetches.Add(1)
	if err := f.wait(ctx, url); err != nil {
		return "", adapter.FetchMeta{}, err
	}
	return f.Name() + " 档案正文 " + url, adapter.FetchMeta{}, nil
}

// networkStream 模型替身按搜索、读取、汇总三步完成子任务。父模型收到派发确认后等待完成通知。
func networkStream(w http.ResponseWriter, _ *http.Request, role, content string) bool {
	var calls []string
	call := func(name, key, value string) {
		args, _ := json.Marshal(map[string]string{key: " " + value + " "})
		i := len(calls)
		calls = append(calls, fmt.Sprintf(`{"index":%d,"id":"call_%d","type":"function","function":{"name":%q,"arguments":%q}}`, i, i, name, args))
	}
	if role == "user" {
		switch content {
		case "搜索", "timeout", "串行":
			call("web_search", "query", content)
		case "读取", "读取timeout":
			call("web_fetch", "url", "https://example.org/"+strings.TrimPrefix(content, "读取"))
		case "并行":
			call("web_search", "query", "并行")
			call("web_fetch", "url", "https://example.org/parallel")
		case "调研":
			calls = append(calls, `{"index":0,"id":"dispatch","type":"function","function":{"name":"dispatch_subagent","arguments":"{\"agent\":\"deep_research\",\"task\":\"调研检索\"}"}}`)
		case "调研检索":
			call("web_search", "query", content)
		default:
			return false
		}
	} else if role == "tool" {
		switch {
		case strings.HasPrefix(content, "task "):
			fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			return true
		case strings.Contains(content, "primary 检索结果 串行"):
			call("web_fetch", "url", "https://example.org/serial")
		case strings.Contains(content, "primary 检索结果 调研检索"):
			call("web_fetch", "url", "https://example.org/archive")
		case content == "primary 档案正文 https://example.org/archive":
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"调研正文已核对"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			return true
		default:
			return false
		}
	} else {
		return false
	}
	fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[%s]}}]}`+"\n\n", strings.Join(calls, ","))
	fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
	return true
}

// TestAPI_ChatNetwork 以独立会话比较同一查询首次执行与后续执行。
func TestAPI_ChatNetwork(t *testing.T) {
	if os.Getenv("COGNIK_API_TEST_DB") == "" {
		t.Skip("请指定独立的 COGNIK_API_TEST_DB")
	}
	primary, backup := &networkFixture{primary: true, pair: make(chan struct{})}, &networkFixture{}
	ts := startAPITestServerWithModels(t, nil, networkStream, func(registry *agent.ToolRegistry, base string) {
		for _, tool := range agenttools.Build(agenttools.Deps{
			Timeout: 120 * time.Millisecond, MaxBytes: 65536,
			SearchChain: adapter.NewSearchChain([]adapter.SearchClient{primary, backup}),
			FetchChain:  adapter.NewFetchChain([]adapter.FetchClient{primary, backup}),
		}) {
			registry.Register(tool)
		}
		factory := agent.NewChatModelFactory()
		factory.BuildFromEnv(base, "", "fixture")
		registry.Register(agent.NewDispatchSubagentTool(map[string]*agent.SubAgent{"deep_research": agent.DeepResearchSubAgent}, factory, registry, 3))
	})
	defer ts.close()
	client := &http.Client{Timeout: 10 * time.Second}
	const n = 24
	for _, step := range []struct{ question, tool, want string }{
		{"直接回答", "", ""},
		{"搜索", "web_search", "primary 检索结果 搜索"},
		{"读取", "web_fetch", "primary 档案正文 https://example.org/"},
		{"串行", "web_fetch", "primary 档案正文 https://example.org/serial"},
		{"并行", "web_fetch", "primary 档案正文 https://example.org/parallel"},
		{"timeout", "web_search", "fallback 检索结果 timeout"},
		{"读取timeout", "web_fetch", "fallback 档案正文 https://example.org/timeout"},
		{"调研", "dispatch_subagent", "调研正文已核对"},
	} {
		group := make([]chatLatencySample, n+1)
		for i := range group {
			thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
			endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
			sample, err := sampleChatLatency(t.Context(), client, endpoint, ts.AdminToken, step.question, step.tool, step.want)
			require.NoError(t, err, step.question)
			require.False(t, sample.textBeforeResult, step.question)
			if step.question == "并行" || step.question == "串行" {
				require.Contains(t, sample.otherResult, "primary 检索结果 "+step.question)
			}
			group[i] = sample
		}
		t.Logf("%s首次 工具=%s 首字=%s 终态=%s", step.question, group[0].tool, group[0].firstText, group[0].done)
		reportChatLatency(t, step.question+"工具", group[1:], func(s chatLatencySample) time.Duration { return s.tool })
		reportChatLatency(t, step.question+"首字", group[1:], func(s chatLatencySample) time.Duration { return s.firstText })
		reportChatLatency(t, step.question+"终态", group[1:], func(s chatLatencySample) time.Duration { return s.done })
	}
	require.EqualValues(t, 5*(n+1), primary.searches.Load())
	require.EqualValues(t, 5*(n+1), primary.fetches.Load())
	require.EqualValues(t, n+1, backup.searches.Load())
	require.EqualValues(t, n+1, backup.fetches.Load())
}
