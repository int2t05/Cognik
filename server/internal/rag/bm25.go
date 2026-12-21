// Package rag 实现自建 RAG 检索引擎。
//
// bm25.go 实现 BM25 倒排索引、中文分词和按文章增量更新。
package rag

import (
	"cmp"
	"container/heap"
	"context"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-ego/gse"
	"golang.org/x/sync/singleflight"
)

// =============================================================================
// Segmenter 接口 + gse 实现
// =============================================================================

// Segmenter 定义分词器接口。
type Segmenter interface {
	// Segment 对文本分词，返回 token 列表。
	Segment(text string) []string
	// Close 释放分词器资源。
	Close()
}

// GseSegmenter 使用 gse 库的中文分词器，纯 Go 无 CGO 依赖。
// Segment 线程安全（HMM 标记器在 Cut 时修改内部状态，需 mu 保护）。
type GseSegmenter struct {
	seg        gse.Segmenter
	mu         sync.Mutex
	dictLoaded bool // 词典是否加载成功，未加载时回退到字符级切分
}

// NewGseSegmenter 创建 gse 分词器实例，首次加载词典约 100-200ms。
func NewGseSegmenter() *GseSegmenter {
	s := &GseSegmenter{}
	if err := s.seg.LoadDict(); err != nil {
		slog.Warn("gse 词典加载失败，分词将回退到字符级切分，BM25 检索质量下降", "error", err)
	} else {
		s.dictLoaded = true
	}
	return s
}

// Segment 对文本分词（线程安全）。词典加载失败时回退字符级切分，确保 BM25 仍可返回结果。
func (s *GseSegmenter) Segment(text string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dictLoaded {
		return s.seg.Cut(text, true) // true = 启用 HMM 分词
	}
	// 回退：字符级切分（isValidToken 会过滤掉无效单字符）
	tokens := make([]string, 0)
	for _, r := range text {
		tokens = append(tokens, string(r))
	}
	return tokens
}

// Close 释放分词器资源（gse 无显式释放需求）。
func (s *GseSegmenter) Close() {}

// Loaded 返回词典是否加载成功，供调用方判断检索质量。
func (s *GseSegmenter) Loaded() bool {
	return s.dictLoaded
}

// =============================================================================
// BM25 常量
// =============================================================================

const (
	// bm25K1 BM25 词频饱和参数，Okapi 推荐值 1.5。
	bm25K1 = 1.5

	// bm25B BM25 文档长度归一化参数，Okapi 推荐值 0.75。
	bm25B = 0.75

	// bm25TagBoost 标签词频倍增系数，标签匹配权重放大（标签词加入 tf 但不计入 docLen）。
	bm25TagBoost = 3

	// bm25TagCacheLimit 限制单次构建保留的分词结果数量。
	bm25TagCacheLimit = 1024

	// bm25DefaultTopK topK <= 0 时的默认返回数。
	bm25DefaultTopK = 10

	// bm25LargeDocCount 文档超量阈值（超过时打 warn）。
	bm25LargeDocCount = 100_000
)

// =============================================================================
// BM25Document — 索引文档
// =============================================================================

// BM25Document 待索引的文档（知识分块）。
type BM25Document struct {
	FullBody    bool     `json:"-"` // 分块与已发布标题和正文完全一致，且未被裁剪
	ChunkID     int64    `json:"chunk_id"`
	ArticleID   int64    `json:"article_id"`
	KBID        int64    `json:"kb_id"`
	Content     string   `json:"content"`
	ChunkIndex  int      `json:"chunk_index"`
	Tags        []string `json:"tags"`         // 文章标签，作为 BM25 关键词补充索引
	Title       string   `json:"title"`        // 文章标题，enriched text 重复两次增加权重
	Source      string   `json:"source"`       // 来源类型
	ArticleType string   `json:"article_type"` // 文章类型，metadata 硬过滤
}

// =============================================================================
// BM25Index — 倒排索引 + 打分
// =============================================================================

// BM25Index 单知识库的倒排索引。超 10 万篇时 recordLargeIndex 打 warn。
type BM25Index struct {
	// 倒排索引：词项 → 分块 ID → 词频。删除分块时只访问其命中的词项。
	inverted map[string]map[int64]int
	pairs    map[uint64]map[int64]struct{}
	// 文档长度：用 token 数而非 rune 计数，避免中英文长度拉伸导致 b 参数归一化失效
	docLens map[int64]int
	// 文档元数据：ChunkID → {ArticleID, ChunkIndex, Content}
	docMeta map[int64]BM25Document
	// 正向索引：文章 ID → 分块 ID → 词项。
	articles map[int64]map[int64][]string
	totalLen int
}

// newBM25Index 创建空的 BM25 索引。
func newBM25Index() *BM25Index {
	return &BM25Index{
		inverted: make(map[string]map[int64]int),
		pairs:    make(map[uint64]map[int64]struct{}),
		docLens:  make(map[int64]int),
		docMeta:  make(map[int64]BM25Document),
		articles: make(map[int64]map[int64][]string),
	}
}

// =============================================================================
// BM25Retriever — 多知识库管理
// =============================================================================

// BM25Snapshot 记录同一数据库快照中的版本及分块。增量快照还包含待替换的文章 ID。
type BM25Snapshot struct {
	Revision   int64
	ArticleIDs []int64
	Documents  []BM25Document
}

// BM25Source 提供共享的索引版本与快照。负版本表示知识库不存在。
type BM25Source interface {
	BM25Revision(ctx context.Context, kbID int64) (int64, error)
	BM25Snapshot(ctx context.Context, kbID int64, since *int64) (BM25Snapshot, error)
}

// BM25Retriever 管理多个知识库的内存索引，按共享版本增量更新。
type BM25Retriever struct {
	segmenter Segmenter
	ttl       time.Duration
	source    BM25Source

	mu      sync.RWMutex
	indexes map[int64]*bm25Entry
	refresh singleflight.Group
}

// bm25Entry 保存可检索分块和上次全量加载时间。
type bm25Entry struct {
	index    *BM25Index
	builtAt  time.Time
	revision int64
}

// NewBM25Retriever 创建 BM25Retriever 实例。ttl 为全量刷新周期，0 禁用定期全量刷新。
func NewBM25Retriever(seg Segmenter, ttl time.Duration) *BM25Retriever {
	return &BM25Retriever{segmenter: seg, ttl: ttl, indexes: make(map[int64]*bm25Entry)}
}

// WithSource 在服务装配时注入共享版本和快照读取器。
func (r *BM25Retriever) WithSource(source BM25Source) *BM25Retriever {
	r.source = source
	return r
}

// BuildIndex 从已知分块构建离线索引。
func (r *BM25Retriever) BuildIndex(kbID int64, docs []BM25Document) {
	idx := r.buildIndex(docs)
	r.mu.Lock()
	r.indexes[kbID] = &bm25Entry{index: idx, builtAt: time.Now()}
	r.mu.Unlock()
}

// bm25Chunk 保存写入索引前已经分词的分块。
type bm25Chunk struct {
	doc         BM25Document
	frequencies map[string]int
	length      int
}

// 保留完整配置键、版本和错误码，避免分词后相似标识符淹没原值。
// 内部前缀与普通分词隔离，复用同一份增量删除记录，不计入正文长度。
var identifierPattern = regexp.MustCompile(`[A-Za-z0-9_]+(?:[.-][A-Za-z0-9_]+)*`)

func identifierTerms(text string) []string {
	var terms []string
	for _, value := range identifierPattern.FindAllString(text, -1) {
		if len(value) < 3 || len(value) > 128 {
			continue
		}
		if !strings.ContainsAny(value, "_.-") && !(strings.ContainsAny(value, "0123456789") && strings.IndexFunc(value, unicode.IsLetter) >= 0) {
			continue
		}
		terms = append(terms, "\x00id:"+value)
	}
	return terms
}

// tokenizeDocument 对分块分词，保持标题和标签的权重。
func (r *BM25Retriever) tokenizeDocument(doc BM25Document, tagTokens map[string][]string) bm25Chunk {
	chunk := bm25Chunk{doc: doc, frequencies: make(map[string]int)}
	text := doc.Content
	if doc.FullBody {
		// 仅对分词输入做全半角归一化，返回给模型的证据保留原文。
		text = normalizeText(text)
	}
	if doc.Title != "" {
		text = doc.Title + " " + doc.Title + " " + text
	}
	for _, token := range r.segmenter.Segment(text) {
		if isValidToken(token) {
			chunk.frequencies[token]++
			chunk.length++
		}
	}
	// 标签增加词频，正文长度仍按标题和正文计算。
	for _, tag := range doc.Tags {
		tokens, cached := tagTokens[tag]
		if !cached {
			tokens = r.segmenter.Segment(tag)
			// 同一文章的分块共享标签，只在当前批次复用原始分词结果。
			if len(tagTokens) < bm25TagCacheLimit {
				tagTokens[tag] = slices.Clone(tokens)
			}
		}
		for _, token := range tokens {
			if isValidToken(token) {
				chunk.frequencies[token] += bm25TagBoost
			}
		}
	}
	for _, key := range identifierTerms(text) {
		chunk.frequencies[key] = 1
	}
	return chunk
}

// add 将分块写入正向和倒排索引，并维护语料长度。
func (idx *BM25Index) add(chunk bm25Chunk) {
	doc := chunk.doc
	idx.docMeta[doc.ChunkID] = doc
	idx.updatePairs(doc, true)
	idx.docLens[doc.ChunkID] = chunk.length
	idx.totalLen += chunk.length
	terms := make([]string, 0, len(chunk.frequencies))
	for term, freq := range chunk.frequencies {
		postings := idx.inverted[term]
		if postings == nil {
			postings = make(map[int64]int)
			idx.inverted[term] = postings
		}
		postings[doc.ChunkID] = freq
		terms = append(terms, term)
	}
	if idx.articles[doc.ArticleID] == nil {
		idx.articles[doc.ArticleID] = make(map[int64][]string)
	}
	idx.articles[doc.ArticleID][doc.ChunkID] = terms
}

// buildIndex 按分块构建全量索引，避免同时保留全量分词中间结果。
func (r *BM25Retriever) buildIndex(docs []BM25Document) *BM25Index {
	idx := newBM25Index()
	tagTokens := make(map[string][]string)
	for _, doc := range docs {
		idx.add(r.tokenizeDocument(doc, tagTokens))
	}
	recordLargeIndex(idx)
	return idx
}

// removeArticle 删除文章的全部旧分块，包括已不再出现的词项。
func (idx *BM25Index) removeArticle(articleID int64) {
	for chunkID, terms := range idx.articles[articleID] {
		for _, term := range terms {
			postings := idx.inverted[term]
			delete(postings, chunkID)
			if len(postings) == 0 {
				delete(idx.inverted, term)
			}
		}
		idx.totalLen -= idx.docLens[chunkID]
		delete(idx.docLens, chunkID)
		idx.updatePairs(idx.docMeta[chunkID], false)
		delete(idx.docMeta, chunkID)
	}
	delete(idx.articles, articleID)
}

// Retrieve 执行 BM25 检索，返回最相关的 topK 个结果。
func (r *BM25Retriever) Retrieve(ctx context.Context, query string, kbID int64, topK int) ([]RetrievalResult, error) {
	return r.RetrieveFiltered(ctx, query, kbID, topK, MetaFilter{})
}

// MetaFilter metadata 硬过滤条件（空值表示不过滤）。
type MetaFilter struct {
	ArticleType string   // 文章类型精确匹配
	Tags        []string // 标签任一匹配（OR）
}

// RetrieveFiltered 带 metadata 硬过滤的 BM25 检索。
// 过滤在评分后、截断前应用：排除 ArticleType/Tags 不匹配的文档。
func (r *BM25Retriever) RetrieveFiltered(ctx context.Context, query string, kbID int64, topK int, filter MetaFilter) ([]RetrievalResult, error) {
	if topK <= 0 {
		topK = bm25DefaultTopK
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// 对查询分词并过滤低质量 token
	phrases := hanPhrases(query)
	identifiers := identifierTerms(query)
	queryTokens := r.segmenter.Segment(query)
	filtered := make([]string, 0, len(queryTokens))
	for _, tok := range queryTokens {
		if isValidToken(tok) {
			filtered = append(filtered, tok)
		}
	}

	var revision int64
	if r.source != nil {
		var err error
		revision, err = r.source.BM25Revision(ctx, kbID)
		if err != nil {
			return nil, err
		}
		if revision < 0 {
			r.mu.Lock()
			delete(r.indexes, kbID)
			r.mu.Unlock()
			return nil, nil
		}
	}

	refreshed := false
	for {
		r.mu.RLock()
		entry := r.indexes[kbID]
		if entry != nil && entry.revision >= revision && (r.source == nil || refreshed || entry.fresh(r.ttl)) {
			results := r.searchIndex(entry.index, filtered, identifiers, phrases, topK, filter)
			r.mu.RUnlock()
			return results, nil
		}
		r.mu.RUnlock()
		if r.source == nil {
			return nil, nil
		}
		found, err := r.refreshIndex(ctx, kbID, revision)
		if err != nil || !found {
			return nil, err
		}
		refreshed = true
	}
}

type bm25Candidate struct {
	chunkID int64
	score   float64
}

// compareBM25Candidates 按分数降序、分块 ID 升序排列。
func compareBM25Candidates(a, b bm25Candidate) int {
	if byScore := cmp.Compare(b.score, a.score); byScore != 0 {
		return byScore
	}
	return cmp.Compare(a.chunkID, b.chunkID)
}

// bm25Candidates 将当前排名最低的候选留在堆顶，便于替换。
type bm25Candidates []bm25Candidate

func (h bm25Candidates) Len() int           { return len(h) }
func (h bm25Candidates) Less(i, j int) bool { return compareBM25Candidates(h[i], h[j]) > 0 }
func (h bm25Candidates) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *bm25Candidates) Push(candidate any) {
	*h = append(*h, candidate.(bm25Candidate))
}
func (h *bm25Candidates) Pop() any {
	last := (*h)[len(*h)-1]
	*h = (*h)[:len(*h)-1]
	return last
}

// EmptySnapshot 只对已经加载且没有可检索分块的快照作出判断。
func (r *BM25Retriever) EmptySnapshot(kbID int64) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry := r.indexes[kbID]
	return entry != nil && len(entry.index.docMeta) == 0
}

// CoversSnapshot 仅在最终结果与当前索引中的完整分块一一对应时成立。
func (r *BM25Retriever) CoversSnapshot(kbID int64, hits []RetrievalResult) bool {
	if len(hits) == 0 {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry := r.indexes[kbID]
	if entry == nil || len(entry.index.docMeta) != len(hits) {
		return false
	}
	seen := make(map[int64]bool, len(hits))
	for _, hit := range hits {
		doc, ok := entry.index.docMeta[hit.ChunkID]
		if !ok || seen[hit.ChunkID] || !hit.FullBody || !doc.FullBody || doc.ArticleID != hit.ArticleID || doc.Content != hit.Content {
			return false
		}
		seen[hit.ChunkID] = true
	}
	return true
}

// searchIndex 从同一个索引状态计算分数、应用过滤并返回结果。
func (r *BM25Retriever) searchIndex(index *BM25Index, tokens, identifiers, phrases []string, topK int, filter MetaFilter) []RetrievalResult {
	if len(index.docMeta) == 0 {
		return nil
	}
	scores := r.scoreQuery(index, tokens)
	index.boostPhrases(scores, phrases)
	// 先按完整标识符覆盖数排序，覆盖数相同时仍按 BM25 排序。
	if len(identifiers) > 0 {
		var highest float64
		for _, score := range scores {
			highest = max(highest, score)
		}
		slices.Sort(identifiers)
		for _, key := range slices.Compact(identifiers) {
			for id := range index.inverted[key] {
				scores[id] += highest + 1
			}
		}
	}

	// 先过滤，再选取 Top K。分数仍使用整个索引的语料统计。
	limit := min(topK, len(scores))
	candidates := make(bm25Candidates, 0, limit)
	hasFilter := filter.ArticleType != "" || len(filter.Tags) > 0
	for chunkID, score := range scores {
		if !(score > 0) || (hasFilter && !matchMeta(index.docMeta[chunkID], filter)) {
			continue
		}
		candidate := bm25Candidate{chunkID: chunkID, score: score}
		if len(candidates) < limit {
			candidates = append(candidates, candidate)
			if len(candidates) == limit && limit < len(scores) {
				heap.Init(&candidates)
			}
		} else if compareBM25Candidates(candidate, candidates[0]) < 0 {
			candidates[0] = candidate
			heap.Fix(&candidates, 0)
		}
	}

	slices.SortFunc(candidates, compareBM25Candidates)
	results := make([]RetrievalResult, 0, len(candidates))
	for _, s := range candidates {
		meta := index.docMeta[s.chunkID]
		results = append(results, RetrievalResult{
			ChunkID:    s.chunkID,
			ArticleID:  meta.ArticleID,
			Content:    meta.Content,
			Score:      s.score,
			Source:     "bm25",
			ChunkIndex: meta.ChunkIndex,
			FullBody:   meta.FullBody,
		})
	}
	return results
}

// matchMeta 判断文档是否满足 metadata 过滤条件（ArticleType 精确 + Tags 任一）。
func matchMeta(doc BM25Document, filter MetaFilter) bool {
	if filter.ArticleType != "" && doc.ArticleType != filter.ArticleType {
		return false
	}
	if len(filter.Tags) > 0 {
		hit := false
		for _, t := range doc.Tags {
			for _, ft := range filter.Tags {
				if t == ft {
					hit = true
					break
				}
			}
			if hit {
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// fresh 判断最近一次全量读取是否仍在有效期内。
func (e *bm25Entry) fresh(ttl time.Duration) bool {
	return e != nil && (ttl <= 0 || time.Since(e.builtAt) <= ttl)
}

// refreshIndex 合并同一知识库的并发加载。调用方评分前再次确认缓存版本。
func (r *BM25Retriever) refreshIndex(ctx context.Context, kbID, revision int64) (bool, error) {
	ready := r.refresh.DoChan(strconv.FormatInt(kbID, 10), func() (any, error) {
		r.mu.RLock()
		current := r.indexes[kbID]
		var since *int64
		if current.fresh(r.ttl) {
			if current.revision >= revision {
				r.mu.RUnlock()
				return true, nil
			}
			lastRevision := current.revision
			since = &lastRevision
		}
		r.mu.RUnlock()

		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		snapshot, err := r.source.BM25Snapshot(loadCtx, kbID, since)
		if err != nil {
			return false, err
		}
		if snapshot.Revision < 0 {
			r.mu.Lock()
			delete(r.indexes, kbID)
			r.mu.Unlock()
			return false, nil
		}
		if since == nil {
			entry := &bm25Entry{index: r.buildIndex(snapshot.Documents), builtAt: time.Now(), revision: snapshot.Revision}
			r.mu.Lock()
			r.indexes[kbID] = entry
			r.mu.Unlock()
			return true, nil
		}

		chunks := make([]bm25Chunk, 0, len(snapshot.Documents))
		tagTokens := make(map[string][]string)
		for _, doc := range snapshot.Documents {
			chunks = append(chunks, r.tokenizeDocument(doc, tagTokens))
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		// 加载期间可能观察到知识库删除，避免将已移除的索引放回缓存。
		if r.indexes[kbID] != current {
			return true, nil
		}
		for _, id := range snapshot.ArticleIDs {
			current.index.removeArticle(id)
		}
		for _, chunk := range chunks {
			current.index.add(chunk)
		}
		current.revision = snapshot.Revision
		recordLargeIndex(current.index)
		return true, nil
	})
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case result := <-ready:
		if result.Err != nil {
			return false, result.Err
		}
		return result.Val.(bool), nil
	}
}

// scoreQuery 计算查询与所有文档的 BM25 分数。
func (r *BM25Retriever) scoreQuery(idx *BM25Index, queryTokens []string) map[int64]float64 {
	// 最大倒排表是候选数的下界，避免常见词命中大量分块时反复扩容。
	capacity := 0
	for _, token := range queryTokens {
		capacity = max(capacity, len(idx.inverted[token]))
	}
	scores := make(map[int64]float64, capacity)
	N := float64(len(idx.docMeta))
	avgdl := 1.0
	if idx.totalLen > 0 {
		avgdl = float64(idx.totalLen) / N
	}

	seenTokens := make(map[string]bool)
	for _, token := range queryTokens {
		if seenTokens[token] {
			continue
		}
		seenTokens[token] = true

		postings, exists := idx.inverted[token]
		if !exists {
			continue
		}

		// IDF = ln((N - n + 0.5) / (n + 0.5) + 1)
		n := float64(len(postings))
		idf := math.Log((N-n+0.5)/(n+0.5) + 1.0)

		for chunkID, freq := range postings {
			docLen := float64(idx.docLens[chunkID])

			// tf_norm = f * (k1 + 1) / (f + k1 * (1 - b + b * dl/avgdl))
			f := float64(freq)
			normFactor := bm25K1 * (1 - bm25B + bm25B*docLen/avgdl)
			tfNorm := (f * (bm25K1 + 1)) / (f + normFactor)

			scores[chunkID] += idf * tfNorm
		}
	}
	return scores
}

// =============================================================================
// token 过滤
// =============================================================================

// isValidToken 判断 token 是否有效，过滤空串、纯空白、纯标点、单字节 token，保留中文单字。
func isValidToken(tok string) bool {
	if tok == "" {
		return false
	}
	// 单字节 token 通常无检索价值（英文单字母）
	if len(tok) == 1 && tok[0] < 128 {
		return false
	}
	// 纯空白
	if strings.TrimSpace(tok) == "" {
		return false
	}
	// 纯标点/符号
	allPunct := true
	for _, r := range tok {
		if !unicode.IsPunct(r) && !unicode.IsSymbol(r) && !unicode.IsSpace(r) {
			allPunct = false
			break
		}
	}
	return !allPunct
}

// recordLargeIndex 文档超量时记录 warn 日志。
func recordLargeIndex(idx *BM25Index) {
	if len(idx.docMeta) > bm25LargeDocCount {
		slog.Warn("BM25 索引文档数超阈值，内存压力升高",
			"doc_count", len(idx.docMeta),
			"threshold", bm25LargeDocCount,
		)
	}
}
