// Package rag 实现自建 RAG 检索引擎。
//
// embedder.go 实现批量文本向量化，自动分页调用 Embedding API。
// 单文本复用有时限的查询缓存，批量请求直接调用提供方。
package rag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"cognik/internal/infra/adapter"
)

// cacheEntry 查询 embedding 缓存条目。
type cacheEntry struct {
	vec      []float32
	dim      int
	expireAt time.Time
}

// queryEmbedCache 有时限和容量上限的查询缓存，合并同键的未完成请求。
// 仅缓存单文本结果，键包含客户端版本、模型和文本。
type queryEmbedCache struct {
	mu      sync.Mutex
	entries map[string]cacheEntry
	pending map[string]*pendingEmbedding
	ttl     time.Duration
	max     int
}

// pendingEmbedding 在最后一个等待者取消时终止上游请求，完成后通过 done 发布结果。
type pendingEmbedding struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	vectors [][]float32
	dim     int
	err     error
}

func newQueryEmbedCache(ttl time.Duration, max int) *queryEmbedCache {
	if max <= 0 {
		max = 1000
	}
	return &queryEmbedCache{
		entries: make(map[string]cacheEntry), pending: make(map[string]*pendingEmbedding), ttl: ttl, max: max,
	}
}

// getOrLoad 原子检查缓存与在途请求，每个等待者使用自己的取消信号。
func (c *queryEmbedCache) getOrLoad(ctx context.Context, key string, fetch func(context.Context) ([][]float32, int, error)) ([][]float32, int, error) {
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && time.Now().Before(entry.expireAt) {
		c.mu.Unlock()
		return [][]float32{slices.Clone(entry.vec)}, entry.dim, nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return nil, 0, err
	}
	call := c.pending[key]
	if call == nil {
		// 任一调用的截止时间仅限制自身等待，最后一个等待者离开才取消上游。
		loadCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &pendingEmbedding{done: make(chan struct{}), cancel: cancel}
		c.pending[key] = call
		go c.load(loadCtx, key, call, fetch)
	}
	call.waiters++
	c.mu.Unlock()

	select {
	case <-call.done:
		vectors := slices.Clone(call.vectors)
		for i, vec := range call.vectors {
			vectors[i] = slices.Clone(vec)
		}
		return vectors, call.dim, call.err
	case <-ctx.Done():
		c.mu.Lock()
		if c.pending[key] == call {
			call.waiters--
			if call.waiters == 0 {
				delete(c.pending, key)
				call.cancel()
			}
		}
		c.mu.Unlock()
		return nil, 0, ctx.Err()
	}
}

// load 保存当前请求的成功结果。被取消且已移除的请求不会覆盖后发请求的缓存。
func (c *queryEmbedCache) load(ctx context.Context, key string, call *pendingEmbedding, fetch func(context.Context) ([][]float32, int, error)) {
	defer call.cancel()
	call.vectors, call.dim, call.err = fetch(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending[key] == call {
		if call.err == nil && len(call.vectors) > 0 {
			c.put(key, call.vectors[0], call.dim)
		}
		delete(c.pending, key)
	}
	close(call.done)
}

// put 写入并按上限淘汰最旧条目。调用方持有缓存锁。
func (c *queryEmbedCache) put(key string, vec []float32, dim int) {
	now := time.Now()
	if len(c.entries) >= c.max {
		// 淘汰过期项；若无过期项，淘汰 expireAt 最早的
		var oldestKey string
		var oldestExp time.Time
		for k, e := range c.entries {
			if !now.Before(e.expireAt) {
				delete(c.entries, k)
				continue
			}
			if oldestKey == "" || e.expireAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = e.expireAt
			}
		}
		if len(c.entries) >= c.max && oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = cacheEntry{vec: slices.Clone(vec), dim: dim, expireAt: now.Add(c.ttl)}
}

// Embedder 批量文本向量化器，封装 EmbeddingClient 的自动分批与部分失败处理。
// client 用 atomic.Pointer 持有，支持 SetClient 热替换（配置变更时由 ConfigReloader 调用），
// 与并发读 Embed/embedBatch 无数据竞争。
type Embedder struct {
	client     atomic.Pointer[embeddingClientVersion]
	revision   atomic.Uint64
	batchSize  int
	queryCache atomic.Pointer[queryEmbedCache] // 查询侧缓存（nil 时禁用）
}

type embeddingClientVersion struct {
	client       adapter.EmbeddingClient
	revision     uint64
	defaultModel string
	textOnly     bool
}

// NewEmbedder 创建 Embedder 实例。client 为 nil 时延迟到 Embed 调用报错。
// batchSize 控制每批最大文本数。
func NewEmbedder(client adapter.EmbeddingClient, batchSize int) *Embedder {
	if batchSize <= 0 {
		batchSize = 20
	}
	e := &Embedder{batchSize: batchSize}
	e.SetClient(client)
	return e
}

// SetQueryCache 启用查询侧 embedding 缓存（仅单文本路径生效，批量旁路）。
func (e *Embedder) SetQueryCache(ttl time.Duration, max int) {
	e.queryCache.Store(newQueryEmbedCache(ttl, max))
}

// SetClient 原子替换内部 Embedding 客户端（配置变更时由 ConfigReloader 调用）。
// client 为 nil 时清空（后续 Embed 调用返回未初始化错误）。
func (e *Embedder) SetClient(client adapter.EmbeddingClient) {
	version := &embeddingClientVersion{client: client, revision: e.revision.Add(1)}
	if provider, ok := client.(interface{ DefaultModel() string }); ok {
		version.defaultModel = provider.DefaultModel()
		version.textOnly = version.defaultModel == ""
	}
	e.client.Store(version)
}

// DefaultModel 返回当前客户端的默认模型，随在线配置一起更新。
func (e *Embedder) DefaultModel() string {
	if backend := e.client.Load(); backend != nil {
		return backend.defaultModel
	}
	return ""
}

// embedSingle 向量化单文本（查询路径），命中缓存则直接返回。
func (e *Embedder) embedSingle(ctx context.Context, backend *embeddingClientVersion, text, model string) ([][]float32, int, error) {
	if cache := e.queryCache.Load(); cache != nil {
		h := sha256.Sum256(fmt.Appendf(nil, "%d\x00%s\x00%s", backend.revision, model, text))
		key := hex.EncodeToString(h[:])
		return cache.getOrLoad(ctx, key, func(loadCtx context.Context) ([][]float32, int, error) {
			return e.embedBatch(loadCtx, backend.client, []string{text}, model)
		})
	}
	return e.embedBatch(ctx, backend.client, []string{text}, model)
}

// Embed 将文本列表批量转换为向量。model 为空时用客户端默认模型。
// 单文本命中查询缓存；批量（索引路径）完全旁路缓存。
func (e *Embedder) Embed(ctx context.Context, texts []string, model string) ([][]float32, int, error) {
	return e.embed(ctx, e.client.Load(), texts, model)
}

// embed 使用调用开始时的客户端快照，避免在线切换时向量与模型标记来自不同版本。
func (e *Embedder) embed(ctx context.Context, backend *embeddingClientVersion, texts []string, model string) ([][]float32, int, error) {
	if len(texts) == 0 {
		return nil, 0, nil
	}
	if backend == nil || backend.client == nil {
		return nil, 0, fmt.Errorf("embedder 未初始化: EmbeddingClient 为 nil")
	}
	if backend.textOnly {
		return nil, 0, fmt.Errorf("当前已关闭向量化")
	}
	// 单文本走缓存路径
	if len(texts) == 1 {
		return e.embedSingle(ctx, backend, texts[0], model)
	}
	return e.embedBatch(ctx, backend.client, texts, model)
}

// embedBatch 批量向量化（自动分页 + 维度校验），不经缓存。
func (e *Embedder) embedBatch(ctx context.Context, client adapter.EmbeddingClient, texts []string, model string) ([][]float32, int, error) {
	var (
		allVectors [][]float32
		dimension  int
	)

	batchSize := e.batchSize
	if provider, ok := client.(interface{ MaxBatchSize(string) int }); ok {
		if limit := provider.MaxBatchSize(model); limit > 0 {
			batchSize = min(batchSize, limit)
		}
	}
	for i := 0; i < len(texts); i += batchSize {
		end := i + batchSize
		if end > len(texts) {
			end = len(texts)
		}
		batch := texts[i:end]
		batchIdx := i / batchSize

		resp, err := client.CreateEmbeddings(ctx, adapter.EmbeddingRequest{
			Model: model,
			Input: batch,
		})
		if err != nil {
			// fail-fast：批次失败立即返回，保留错误上下文便于调试
			return nil, 0, fmt.Errorf("第 %d 批 embedding 失败 (texts[%d:%d], 共 %d 条): %w",
				batchIdx, i, end, len(batch), err)
		}

		// 校验维度一致性：各批次必须返回相同维度
		if dimension == 0 && resp.Dimension > 0 {
			dimension = resp.Dimension
		} else if resp.Dimension > 0 && resp.Dimension != dimension {
			return nil, 0, fmt.Errorf("第 %d 批 embedding 维度不一致: 预期 %d, 实际 %d (可能中途模型变更)",
				batchIdx, dimension, resp.Dimension)
		}

		allVectors = append(allVectors, resp.Embeddings...)
	}

	return allVectors, dimension, nil
}
