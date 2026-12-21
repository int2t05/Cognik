// Package tools_test 验证网络工具在响应超时时及时尝试后备提供方。
package tools_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"cognik/internal/agent/tools"
	"cognik/internal/infra/adapter"

	"github.com/stretchr/testify/require"
)

type webToolBackend struct {
	name string
	wait bool
}

func (b webToolBackend) Name() string { return b.name }

func (b webToolBackend) Search(ctx context.Context, _ string, _ int) ([]adapter.WebSearchResult, error) {
	if b.wait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []adapter.WebSearchResult{{Title: b.name, URL: "https://example.org/"}}, nil
}

func (b webToolBackend) Fetch(ctx context.Context, _ string) (string, adapter.FetchMeta, error) {
	if b.wait {
		<-ctx.Done()
		return "", adapter.FetchMeta{}, ctx.Err()
	}
	return b.name, adapter.FetchMeta{}, nil
}

func TestWebSearchPreservesFallbackTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		search := tools.NewWebSearchTool(adapter.NewSearchChain([]adapter.SearchClient{
			webToolBackend{name: "首选", wait: true},
			webToolBackend{name: "第二", wait: true},
			webToolBackend{name: "搜索后备"},
		}), 30*time.Second)
		started := time.Now()
		result, err := search.Call(t.Context(), `{"query":"deployment guide"}`, nil)
		require.NoError(t, err)
		require.Contains(t, result, "搜索后备")
		require.Equal(t, 20*time.Second, time.Since(started))
	})
}

func TestWebFetchSharesToolDeadlineWithFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain := adapter.NewFetchChain([]adapter.FetchClient{
			webToolBackend{name: "首选", wait: true},
			webToolBackend{name: "网页后备"},
		})
		fetch := tools.NewWebFetchTool(chain, 1024, 30*time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		started := time.Now()
		content, err := fetch.Call(ctx, `{"url":"https://example.org/"}`, nil)
		require.NoError(t, err)
		require.Equal(t, "网页后备", content)
		require.Equal(t, 6*time.Second, time.Since(started))
	})
}

func TestWebFetchStopsAtToolDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stalled := webToolBackend{name: "无响应", wait: true}
		chain := adapter.NewFetchChain([]adapter.FetchClient{stalled, stalled})
		fetch := tools.NewWebFetchTool(chain, 1024, 30*time.Second)
		started := time.Now()
		_, err := fetch.Call(t.Context(), `{"url":"https://example.org/"}`, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 30*time.Second, time.Since(started))
	})
}
