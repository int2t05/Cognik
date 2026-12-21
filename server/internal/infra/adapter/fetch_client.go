// 页面提取后端抽象与降级链。
//
// FetchChain 按优先级尝试后端，首个成功则返回：
// Firecrawl API（JS 渲染并提取 Markdown）→ 本地 HTTP 静态正文提取。
package adapter

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// FetchMeta 页面元数据。
type FetchMeta struct {
	ETag         string       `json:"-"`
	LastModified string       `json:"-"`
	Tables       []TableRange `json:"-"`
	Title        string       `json:"title"`
	FinalURL     string       `json:"-"`
	AnchorRune   *int         `json:"-"`
	Anchor       string       `json:"-"`
}

// TableRange 以归一化正文字符位置记录表头和整张表的半开区间。
type TableRange struct {
	Start, HeaderEnd, End int
}

// FetchClient 页面提取后端抽象。
type FetchClient interface {
	Fetch(ctx context.Context, url string) (markdown string, meta FetchMeta, err error)
	Name() string
}

// FetchChain 提取降级链：按优先级尝试后端，首个成功则返回。
type FetchChain struct {
	backends []FetchClient
}

// NewFetchChain 创建提取降级链（末尾应为本地兜底）。
func NewFetchChain(backends []FetchClient) *FetchChain {
	return &FetchChain{backends: backends}
}

// Fetch 按降级链尝试提取，首个成功则返回。SSRF 防护：拒绝内网地址。
func (c *FetchChain) Fetch(ctx context.Context, rawURL string) (string, FetchMeta, error) {
	if err := validateURL(rawURL); err != nil {
		return "", FetchMeta{}, fmt.Errorf("URL 安全检查失败: %w", err)
	}
	if len(c.backends) == 0 {
		return "", FetchMeta{}, fmt.Errorf("提取降级链为空，无可用后端")
	}
	var lastErr error
	for i, backend := range c.backends {
		if err := ctx.Err(); err != nil {
			return "", FetchMeta{}, err
		}
		attempt, cancel := withFallbackBudget(ctx, len(c.backends)-i)
		md, meta, err := backend.Fetch(attempt, rawURL)
		cancel()
		if err := ctx.Err(); err != nil {
			return "", FetchMeta{}, err
		}
		if err == nil && md != "" {
			return md, meta, nil
		}
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", backend.Name(), err)
		}
	}
	if lastErr != nil {
		return "", FetchMeta{}, fmt.Errorf("所有提取后端不可用，最后错误: %w", lastErr)
	}
	return "", FetchMeta{}, fmt.Errorf("所有提取后端返回空内容")
}

// validateURL SSRF 防护：只允许 http/https + 公网地址（拒绝 localhost/内网/云元数据）。
func validateURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("URL 解析失败: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("只允许 http/https 协议，当前: %s", u.Scheme)
	}
	host := u.Hostname()
	if host == "" || u.User != nil || strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return fmt.Errorf("目标地址无效")
	}
	if ip, err := netip.ParseAddr(host); err == nil && !publicIP(ip) {
		return fmt.Errorf("拒绝非公网地址")
	}
	return nil
}

var nonPublicRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2002::/16"),
}

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, network := range nonPublicRanges {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

// Firecrawl API 客户端（降级链首选，需 API Key）

// FirecrawlClient Firecrawl 页面提取客户端（URL → 干净 Markdown，JS 渲染）。
type FirecrawlClient struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
}

// NewFirecrawlClient 创建 Firecrawl 客户端。
func NewFirecrawlClient(apiKey string) *FirecrawlClient {
	return &FirecrawlClient{
		apiKey:  apiKey,
		baseURL: "https://api.firecrawl.dev",
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// Name 返回后端名。
func (c *FirecrawlClient) Name() string { return "firecrawl" }

type firecrawlRequest struct {
	URL     string   `json:"url"`
	Formats []string `json:"formats"`
}

type firecrawlResponse struct {
	Data struct {
		Markdown string `json:"markdown"`
		Metadata struct {
			Title string `json:"title"`
		} `json:"metadata"`
	} `json:"data"`
}

// Fetch POST /v2/scrape { url, formats: ["markdown"] }。
func (c *FirecrawlClient) Fetch(ctx context.Context, targetURL string) (string, FetchMeta, error) {
	reqBody, _ := json.Marshal(firecrawlRequest{URL: targetURL, Formats: []string{"markdown"}})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v2/scrape", bytes.NewReader(reqBody))
	if err != nil {
		return "", FetchMeta{}, fmt.Errorf("创建 Firecrawl 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", FetchMeta{}, fmt.Errorf("Firecrawl 请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", FetchMeta{}, fmt.Errorf("Firecrawl 返回 HTTP %d", resp.StatusCode)
	}

	var fcResp firecrawlResponse
	if err := json.NewDecoder(resp.Body).Decode(&fcResp); err != nil {
		return "", FetchMeta{}, fmt.Errorf("解析 Firecrawl 响应失败: %w", err)
	}

	return fcResp.Data.Markdown, FetchMeta{
		Title: fcResp.Data.Metadata.Title,
	}, nil
}

// LocalFetchClient 本地页面提取兜底，将静态 HTML 正文转为纯文本。
// 无 JS 渲染，简单静态页面可用。不依赖任何外部服务。
type LocalFetchClient struct {
	httpClient *http.Client
	pages      pageCache
}

// 直连出现网络错误时，允许通过已配置的 HTTP 代理建立 HTTPS 隧道。
// CONNECT 使用本地核验过的公网 IP，Host 和证书校验仍使用原域名。
type pageFallbackTransport struct {
	direct http.RoundTripper
	proxy  func(*http.Request) (*url.URL, error)
	lookup func(context.Context, string, string) ([]netip.Addr, error)
}

func (p pageFallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := p.direct.RoundTrip(req)
	var networkErr *net.OpError
	if err == nil || req.URL.Scheme != "https" || req.Method != http.MethodGet || req.Context().Err() != nil || !errors.As(err, &networkErr) {
		return resp, err
	}
	proxy, proxyErr := p.proxy(req)
	if proxyErr != nil || proxy == nil || proxy.Scheme != "http" {
		return nil, err
	}
	host, port := req.URL.Hostname(), req.URL.Port()
	if port == "" {
		port = "443"
	}
	addresses, lookupErr := p.lookup(req.Context(), "ip", host)
	if lookupErr != nil {
		return nil, lookupErr
	}
	for _, ip := range addresses {
		if !publicIP(ip) {
			continue
		}
		pinned := req.Clone(req.Context())
		pinned.Host = req.URL.Host
		pinned.URL.Host = net.JoinHostPort(ip.String(), port)
		tunnel := &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{ServerName: host}, TLSHandshakeTimeout: 5 * time.Second, DisableKeepAlives: true}
		res, tunnelErr := tunnel.RoundTrip(pinned)
		if res != nil {
			res.Request = req
		}
		return res, tunnelErr
	}
	return nil, fmt.Errorf("目标未解析到可连接的公网地址")
}

// NewLocalFetchClient 创建本地提取客户端（始终在降级链末尾）。
func NewLocalFetchClient() *LocalFetchClient {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			dialer := net.Dialer{Timeout: 5 * time.Second}
			for _, ip := range addresses {
				if !publicIP(ip) {
					continue
				}
				// 直接连接已校验的 IP，保留原 Host 与 TLS 主机名校验。
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("目标未解析到可连接的公网地址")
		},
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     30 * time.Second,
	}
	return &LocalFetchClient{
		httpClient: &http.Client{Timeout: 10 * time.Second, Transport: pageFallbackTransport{transport, http.ProxyFromEnvironment, net.DefaultResolver.LookupNetIP},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				// 版本标记只属于原请求地址，不转交给重定向目标。
				req.Header.Del("If-None-Match")
				req.Header.Del("If-Modified-Since")
				if len(via) >= 10 {
					return fmt.Errorf("重定向次数过多")
				}
				return validateURL(req.URL.String())
			}},
	}
}

// Name 返回后端名。
func (c *LocalFetchClient) Name() string { return "local" }

// PageStatusError 让来源复查区分撤回信号和暂时访问失败。
type PageStatusError int

func (e PageStatusError) Error() string {
	return fmt.Sprintf("本地请求返回 HTTP %d", int(e))
}

// Fetch 抓取静态 HTML，优先返回具有正文标记的可见内容。
func (c *LocalFetchClient) Fetch(ctx context.Context, targetURL string) (string, FetchMeta, error) {
	if err := validateURL(targetURL); err != nil {
		return "", FetchMeta{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", FetchMeta{}, fmt.Errorf("创建本地请求失败: %w", err)
	}
	req.Header.Set("User-Agent", "Cognik (AI Ops Assistant)")
	scope, scoped := ctx.Value(pageScopeKey{}).(pageScope)
	key := pageKey{scope, targetURL}
	var previous *cachedPage
	if scoped {
		previous = c.pages.lookup(key)
		if previous != nil {
			if previous.meta.ETag != "" {
				req.Header.Set("If-None-Match", previous.meta.ETag)
			} else {
				req.Header.Set("If-Modified-Since", previous.meta.LastModified)
			}
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", FetchMeta{}, fmt.Errorf("本地请求失败: %w", err)
	}
	defer resp.Body.Close()

	var next *cachedPage
	direct := scoped && resp.Request.Response == nil && resp.Request.URL.String() == req.URL.String()
	if scoped {
		if resp.StatusCode == http.StatusNotModified && direct && previous != nil {
			if tag := resp.Header.Get("ETag"); previous.meta.ETag != "" && tag != "" &&
				strings.TrimPrefix(tag, "W/") != strings.TrimPrefix(previous.meta.ETag, "W/") {
				c.pages.replace(key, previous, nil)
				return "", FetchMeta{}, fmt.Errorf("来源返回的 304 版本标记不匹配")
			}
			if !cacheablePage(resp.Header) {
				c.pages.replace(key, previous, nil)
			}
			return previous.body, previous.metaCopy(), nil
		}
		// 只有成功解析的新正文可以替换旧版本，失败时不返回历史内容。
		defer func() { c.pages.replace(key, previous, next) }()
	}
	if resp.StatusCode != http.StatusOK {
		return "", FetchMeta{}, PageStatusError(resp.StatusCode)
	}

	meta := FetchMeta{FinalURL: resp.Request.URL.String()}
	text, err := extractPageHTML(io.LimitReader(resp.Body, 5*1024*1024), req.URL.Fragment, &meta)
	if err != nil {
		return "", FetchMeta{}, fmt.Errorf("读取响应失败: %w", err)
	}
	if text == "" {
		return "", meta, fmt.Errorf("本地提取内容为空（可能是 JS 渲染页面）")
	}
	if meta.AnchorRune != nil {
		meta.Anchor = req.URL.Fragment
	}
	if direct && cacheablePage(resp.Header) {
		next = newCachedPage(text, meta, resp.Header)
		if next != nil {
			meta.ETag, meta.LastModified = next.meta.ETag, next.meta.LastModified
		}
	}
	return text, meta, nil
}

// extractPageHTML 优先选取网页正文，缺少可见正文标记时退回 body。
func extractPageHTML(reader io.Reader, fragment string, meta *FetchMeta) (string, error) {
	doc, err := html.Parse(reader)
	if err != nil {
		return "", err
	}
	for node := range doc.Descendants() {
		switch node.DataAtom {
		case atom.Title:
			if node.Parent.DataAtom == atom.Head {
				meta.Title = pageText(node, "", &FetchMeta{})
			}
		case atom.Body:
			if main := pageMain(node); main != nil {
				if text := pageText(main, fragment, meta); text != "" {
					return text, nil
				}
			}
			return pageText(node, fragment, meta), nil
		}
	}
	return "", nil
}

func pageMain(node *html.Node) *html.Node {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type != html.ElementNode || skipPageElement(child) {
			continue
		}
		if child.DataAtom == atom.Main {
			return child
		}
		for _, attr := range child.Attr {
			if (attr.Key == "role" || attr.Key == "id") && attr.Val == "main" {
				return child
			}
		}
		if main := pageMain(child); main != nil {
			return main
		}
	}
	return nil
}

// pageText 保留块级文本之间的边界，同时保持行内代码和强调内容的连续性。
func pageText(root *html.Node, fragment string, meta *FetchMeta) string {
	var out strings.Builder
	meta.Tables, meta.AnchorRune = nil, nil
	pos := 0
	var space rune
	anchorPending := false
	// 在写入时折叠空白，使锚点和表格位置直接对应最终正文。
	write := func(value string) {
		for _, r := range value {
			if unicode.IsSpace(r) {
				if space == 0 {
					space = ' '
				}
				continue
			}
			if space != 0 && pos > 0 {
				out.WriteRune(space)
				pos++
			}
			space = 0
			if anchorPending {
				start := pos
				meta.AnchorRune = &start
				anchorPending = false
			}
			out.WriteRune(r)
			pos++
		}
	}
	var visit func(*html.Node, *TableRange)
	visit = func(node *html.Node, table *TableRange) {
		if node.Type == html.TextNode {
			write(node.Data)
			return
		}
		if node.Type != html.ElementNode || skipPageElement(node) {
			return
		}
		if fragment != "" && meta.AnchorRune == nil && !anchorPending {
			for _, attr := range node.Attr {
				if (attr.Key == "id" || node.DataAtom == atom.A && attr.Key == "name") && attr.Val == fragment {
					anchorPending = true
					break
				}
			}
		}
		switch node.DataAtom {
		case atom.Table:
			table = &TableRange{Start: pos}
			space = '\n'
			defer func() {
				table.End = pos
				if table.HeaderEnd > table.Start && table.HeaderEnd < table.End {
					meta.Tables = append(meta.Tables, *table)
				}
				space = '\n'
			}()
		case atom.Thead:
			if table != nil {
				defer func() { table.HeaderEnd = pos }()
			}
		case atom.Tr:
			space = '\n'
			first := table != nil && table.Start == pos
			defer func() {
				write(" |")
				space = '\n'
				// 没有 thead 时仅认首行全为列标题的简单表格。
				if first && columnHeadings(node) {
					table.HeaderEnd = pos
				}
			}()
		case atom.Td, atom.Th:
			write(" | ")
			for _, attr := range node.Attr {
				if attr.Key == "rowspan" || attr.Key == "colspan" {
					if n, err := strconv.ParseUint(attr.Val, 10, 16); err == nil && n != 1 {
						write("[" + attr.Key + "=" + strconv.FormatUint(n, 10) + "] ")
					}
				}
			}
		case atom.Article, atom.Aside, atom.Blockquote, atom.Br, atom.Dd, atom.Details, atom.Div, atom.Dl, atom.Dt,
			atom.Figcaption, atom.Figure, atom.Footer, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6,
			atom.Header, atom.Hr, atom.Li, atom.Main, atom.Ol, atom.P, atom.Pre, atom.Section, atom.Summary, atom.Ul:
			write(" ")
			defer write(" ")
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child, table)
		}
	}
	visit(root, nil)
	return out.String()
}

// columnHeadings 排除混有数据单元格的行标题。
func columnHeadings(row *html.Node) bool {
	found := false
	for n := row.FirstChild; n != nil; n = n.NextSibling {
		if n.DataAtom == atom.Td {
			return false
		}
		if n.DataAtom == atom.Th {
			found = true
		}
	}
	return found
}

func skipPageElement(node *html.Node) bool {
	switch node.DataAtom {
	case atom.Script, atom.Style, atom.Noscript, atom.Iframe, atom.Nav, atom.Svg, atom.Template:
		return true
	}
	for _, attr := range node.Attr {
		if attr.Key == "hidden" || (attr.Key == "aria-hidden" && strings.EqualFold(attr.Val, "true")) {
			return true
		}
	}
	return false
}
