// 公开网页的条件请求缓存。每次都向原站核验，不离线复用。
package adapter

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
)

type pageScopeKey struct{}
type pageScope struct{ userID, kbID int64 }
type pageKey struct {
	pageScope
	url string
}

// WithPageScope 仅为具有明确用户和知识库的调研启用条件请求。
func WithPageScope(ctx context.Context, userID, kbID int64) context.Context {
	if userID <= 0 || kbID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, pageScopeKey{}, pageScope{userID, kbID})
}

type cachedPage struct {
	body string
	meta FetchMeta
}

// 锚点和表格位置在调用方可变，避免不同请求共享可写内存。
func (p *cachedPage) metaCopy() FetchMeta {
	meta := p.meta
	meta.Tables = slices.Clone(meta.Tables)
	if meta.AnchorRune != nil {
		pos := *meta.AnchorRune
		meta.AnchorRune = &pos
	}
	return meta
}

func cacheablePage(h http.Header) bool {
	control := strings.ToLower(strings.Join(h.Values("Cache-Control"), ","))
	return !strings.Contains(control, "no-store") && !strings.Contains(control, "private") &&
		h.Get("Set-Cookie") == "" && h.Get("Vary") == ""
}

// 限制每页保留的正文与元数据，缺少有效验证器的页面直接跳过。
func newCachedPage(body string, meta FetchMeta, h http.Header) *cachedPage {
	etag, modified := h.Get("ETag"), h.Get("Last-Modified")
	if _, err := http.ParseTime(modified); err != nil {
		modified = ""
	}
	if (etag == "" && modified == "") || len(body)+len(meta.Title)+len(meta.FinalURL)+len(etag)+len(meta.Tables)*24 > 256<<10 {
		return nil
	}
	meta.ETag, meta.LastModified = etag, modified
	p := &cachedPage{body: body, meta: meta}
	p.meta = p.metaCopy()
	return p
}

// 每个抓取客户端最多保留 64 页，按写入顺序淘汰。
type pageCache struct {
	mu    sync.Mutex
	keys  []pageKey
	pages map[pageKey]*cachedPage
}

func (c *pageCache) lookup(key pageKey) *cachedPage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pages[key]
}

// 只替换请求开始时读到的版本，防止迟到的响应覆盖并发更新。
func (c *pageCache) replace(key pageKey, old, next *cachedPage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pages[key] != old || old == next {
		return
	}
	if old != nil {
		i := slices.Index(c.keys, key)
		c.keys = slices.Delete(c.keys, i, i+1)
		delete(c.pages, key)
	}
	if next == nil {
		return
	}
	if c.pages == nil {
		c.pages = make(map[pageKey]*cachedPage)
	}
	if len(c.keys) == 64 {
		delete(c.pages, c.keys[0])
		c.keys = slices.Delete(c.keys, 0, 1)
	}
	c.keys = append(c.keys, key)
	c.pages[key] = next
}
