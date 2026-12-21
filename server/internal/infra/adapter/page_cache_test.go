// 在本地模拟原站，逐次核对实际发出的请求头与返回正文。
package adapter

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type pageTransport func(*http.Request) *http.Response

func (f pageTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := f(r)
	resp.Request = r
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	return resp, nil
}

func TestScopedPageRevalidation(t *testing.T) {
	const address = "https://docs.example.org/guide#fees"
	const date = "Wed, 21 Oct 2015 07:28:00 GMT"
	client := NewLocalFetchClient()
	ctx := WithPageScope(t.Context(), 1, 2)
	for _, step := range []struct {
		ctx            context.Context
		etag, modified string
		status         int
		payload, want  string
	}{
		{ctx, "", "", 200, "初版", "初版"},
		{WithPageScope(t.Context(), 2, 2), "", "", 304, "", ""},
		{WithPageScope(t.Context(), 1, 3), "", "", 304, "", ""},
		{t.Context(), "", "", 304, "", ""},
		{ctx, `"v1"`, "", 304, "", "初版"},
		{ctx, `"v1"`, "", 200, "修订", "修订"},
		{ctx, "", date, 304, "", "修订"},
		{ctx, "", date, 410, "", ""},
		{ctx, "", "", 304, "", ""},
	} {
		client.httpClient.Transport = pageTransport(func(r *http.Request) *http.Response {
			require.Equal(t, step.etag, r.Header.Get("If-None-Match"))
			require.Equal(t, step.modified, r.Header.Get("If-Modified-Since"))
			h := make(http.Header)
			if step.payload == "初版" {
				h.Set("ETag", `"v1"`)
			}
			if step.payload == "修订" {
				h.Set("Last-Modified", date)
			}
			return &http.Response{StatusCode: step.status, Header: h, Body: io.NopCloser(strings.NewReader(`<main><p id="fees">` + step.payload + "</p></main>"))}
		})
		body, meta, err := client.Fetch(step.ctx, address)
		require.Equal(t, step.want, body)
		if step.want == "" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		if step.want == "初版" {
			require.Equal(t, `"v1"`, meta.ETag)
		} else {
			require.Equal(t, date, meta.LastModified)
		}
		require.NotNil(t, meta.AnchorRune)
		require.Zero(t, *meta.AnchorRune)
		*meta.AnchorRune = 99
	}
}

func TestPageValidatorsStayAtOrigin(t *testing.T) {
	client := NewLocalFetchClient()
	ctx := WithPageScope(t.Context(), 1, 2)
	const address = "https://docs.example.org/a"
	calls := 0
	client.httpClient.Transport = pageTransport(func(r *http.Request) *http.Response {
		calls++
		h := make(http.Header)
		if calls == 2 {
			require.Equal(t, `"v1"`, r.Header.Get("If-None-Match"))
			h.Set("Location", "https://manual.example.net/b")
			return &http.Response{StatusCode: 302, Header: h}
		}
		require.Empty(t, r.Header.Get("If-None-Match"))
		h.Set("ETag", `"v1"`)
		if calls == 4 {
			h.Set("Cache-Control", "no-store")
		}
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader("<p>公开指南</p>"))}
	})
	for range 4 {
		_, _, err := client.Fetch(ctx, address)
		require.NoError(t, err)
	}
	require.Equal(t, 5, calls)
}

// 模拟最早发出的请求最后返回，且缓存达到页面上限。
func TestPageCacheRejectsLateReplacement(t *testing.T) {
	var cache pageCache
	key := pageKey{pageScope{1, 1}, "https://example.org"}
	old, current := &cachedPage{body: "旧版"}, &cachedPage{body: "现版"}
	cache.replace(key, nil, old)
	cache.replace(key, old, current)
	cache.replace(key, old, &cachedPage{body: "迟到版本"})
	require.Same(t, current, cache.lookup(key))
	for i := range 64 {
		cache.replace(pageKey{pageScope{1, int64(i + 2)}, key.url}, nil, current)
	}
	require.Nil(t, cache.lookup(key))
	require.Len(t, cache.pages, 64)
	require.Len(t, cache.keys, 64)
}
