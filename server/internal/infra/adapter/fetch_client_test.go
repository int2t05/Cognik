// Package adapter 验证自动抓取的出站边界。
package adapter

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type failedPageTransport struct{ err error }

func (f failedPageTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestPageProxyFallback(t *testing.T) {
	hits := make(chan string, 2)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- r.Method + " " + r.Host
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	u, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	reset := &net.OpError{Op: "read", Net: "tcp", Err: io.ErrUnexpectedEOF}
	ips := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	p := pageFallbackTransport{
		direct: failedPageTransport{reset},
		proxy:  http.ProxyURL(u),
		lookup: func(_ context.Context, _, host string) ([]netip.Addr, error) {
			require.Equal(t, "docs.example.org", host)
			return ips, nil
		},
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://docs.example.org:8443/manual", nil)
	require.NoError(t, err)
	_, err = p.RoundTrip(req)
	require.ErrorContains(t, err, "公网")
	require.Empty(t, hits)

	ips = append(ips, netip.MustParseAddr("93.184.216.34"))
	_, err = p.RoundTrip(req)
	require.Error(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, "CONNECT 93.184.216.34:8443", <-hits)
	require.Equal(t, "docs.example.org:8443", req.URL.Host)

	p.proxy = http.ProxyURL(nil)
	_, err = p.RoundTrip(req)
	require.ErrorIs(t, err, reset)
	p.proxy = func(*http.Request) (*url.URL, error) {
		t.Fatal("非网络错误或已收到响应时不应尝试代理")
		return nil, nil
	}
	p.direct = failedPageTransport{io.EOF}
	_, err = p.RoundTrip(req)
	require.ErrorIs(t, err, io.EOF)
	p.direct = pageTransport(func(*http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusGone}
	})
	resp, err := p.RoundTrip(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusGone, resp.StatusCode)
}

func TestLocalFetchRejectsLoopbackBeforeSendingRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("抓取器访问了回环地址")
	}))
	defer server.Close()
	_, _, err := NewLocalFetchClient().Fetch(t.Context(), server.URL)
	require.ErrorContains(t, err, "非公网地址")
}

type pageFixture string

func TestFetchTableColumns(t *testing.T) {
	layout := pageFixture(`<main>前言📦<table><thead><tr><th>场馆</th><th>平日（元）</th><th>周末（元）</th></tr></thead><tbody><tr id="east"><td>东馆</td><td></td><td>13</td></tr><tr><td colspan="3">节假日除外</td></tr></tbody></table>后记</main>`)
	client := &LocalFetchClient{httpClient: &http.Client{Transport: layout}}
	body, meta, err := client.Fetch(t.Context(), "https://docs.example.org/fees#east")
	require.NoError(t, err)
	require.Len(t, meta.Tables, 1)
	tab := meta.Tables[0]
	text := []rune(body)
	require.Equal(t, "| 场馆 | 平日（元） | 周末（元） |", strings.TrimSpace(string(text[tab.Start:tab.HeaderEnd])))
	require.NotNil(t, meta.AnchorRune)
	require.Equal(t, "| 东馆 | | 13 |\n| [colspan=3] 节假日除外 |", string(text[*meta.AnchorRune:tab.End]))
}

func TestLocalFetchAnchorPosition(t *testing.T) {
	layout := pageFixture(`<main><p id="head">前文  📦</p><div hidden id="secret">隐藏</div><h2 id="费用">费用标准</h2><p>每次<a name="price"></a>13元</p></main>`)
	client := &LocalFetchClient{httpClient: &http.Client{Transport: layout}}
	for fragment, want := range map[string]string{"head": "前文", "费用": "费用标准", "price": "13元", "secret": "", "missing": ""} {
		body, meta, err := client.Fetch(t.Context(), "https://docs.example.org/guide#"+fragment)
		require.NoError(t, err)
		if want == "" {
			require.Nil(t, meta.AnchorRune)
			require.Empty(t, meta.Anchor)
			continue
		}
		require.NotNil(t, meta.AnchorRune)
		require.Equal(t, fragment, meta.Anchor)
		require.True(t, strings.HasPrefix(string([]rune(body)[*meta.AnchorRune:]), want))
	}
}

func (fixture pageFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(fixture))), Request: req}, nil
}

func TestLocalFetchPrefersMainAndPreservesWordBoundaries(t *testing.T) {
	const address = "https://docs.example.org/guide"
	layout := "<html><head><title>Git &amp; 工具</title></head><body>" +
		"<header>" + strings.Repeat("站点导航 ", 1400) + "</header>" +
		"<div id=\"main\" hidden>隐藏容器</div><div id=\"main\"><nav>章节目录</nav>" +
		"<p>使用 <code>git <em>revert</em></code></p><p>会追加新提交。</p>" +
		"<p aria-hidden=\"true\">弹窗内容</p><script>忽略脚本</script></div><footer>站点页脚</footer></body></html>"
	client := &LocalFetchClient{httpClient: &http.Client{Transport: pageFixture(layout)}}
	body, meta, err := client.Fetch(t.Context(), address)
	require.NoError(t, err)
	require.Equal(t, FetchMeta{Title: "Git & 工具", FinalURL: address}, meta)
	require.Less(t, len(body), 200, "正文提取仍保留了站点导航")
	require.Equal(t, "使用 git revert 会追加新提交。", body)
}

func TestLocalFetchUsesBodyWhenMainIsEmpty(t *testing.T) {
	layout := "<body><nav>导航</nav><main><span hidden>无关内容</span></main>" +
		"<article><p>正文</p><ul><li>事项一</li><li>事项二</li></ul></article></body>"
	client := &LocalFetchClient{httpClient: &http.Client{Transport: pageFixture(layout)}}
	body, _, err := client.Fetch(t.Context(), "https://docs.example.org/guide")
	require.NoError(t, err)
	require.Equal(t, "正文 事项一 事项二", body)
}
