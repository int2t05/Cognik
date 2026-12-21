// Package tools 提供 Agent 内置工具集。
//
// kb_store_impl.go：KBStore 实现——检索复用 RAG 引擎，CRUD 包装 KnowledgeService。
package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"cognik/internal/agent"
	"cognik/internal/domain/knowledge"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/metrics"
	"cognik/internal/rag"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/dto/response"
)

// kbStoreImpl KBStore 实现：检索复用 RAG 引擎，CRUD 委托 KnowledgeService。
type kbStoreImpl struct {
	vectorRetriever *rag.VectorRetriever
	bm25Retriever   *rag.BM25Retriever
	reranker        adapter.Reranker
	retrievalK      int                      // 两阶段候选池：retrieve retrievalK → rerank → 截到 limit
	evaluator       rag.SufficiencyEvaluator // CRAG 充分性评估器（nil 时跳过 verdict）
	articleSvc      *knowledge.KnowledgeService
	vectorWait      time.Duration
}

// DefaultVectorWait 是已有关键词候选时等待向量检索的默认时长。
const DefaultVectorWait = 3 * time.Second

// KBStoreOption 配置知识库工具的检索行为。
type KBStoreOption func(*kbStoreImpl)

// WithVectorWait 设置关键词命中时，检索启动后等待向量结果的时限。
func WithVectorWait(wait time.Duration) KBStoreOption {
	return func(s *kbStoreImpl) {
		if wait > 0 {
			s.vectorWait = wait
		}
	}
}

// NewKBStoreImpl 创建 KBStore 实现。
// vectorRetriever/bm25Retriever/reranker 用于 search；articleSvc 用于 CRUD。
// retrievalK 为两阶段候选池大小（< limit 时回退为 limit），0 时用 limit。
// evaluator 为 CRAG 充分性评估器（nil 时跳过 verdict，仅返回 entries）。
func NewKBStoreImpl(vr *rag.VectorRetriever, br *rag.BM25Retriever, rr adapter.Reranker, svc *knowledge.KnowledgeService, retrievalK int, evaluator rag.SufficiencyEvaluator, opts ...KBStoreOption) KBStore {
	s := &kbStoreImpl{
		vectorRetriever: vr,
		bm25Retriever:   br,
		reranker:        rr,
		retrievalK:      retrievalK,
		evaluator:       evaluator,
		articleSvc:      svc,
		vectorWait:      DefaultVectorWait,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

type vectorSearchResult struct {
	hits []rag.RetrievalResult
	err  error
}

// Search 封装纯检索原语：BM25 + pgvector → RRF 融合 → cross-encoder rerank → CRAG 评估。
// 不含 query_rewrite/multi_route——Agent ReAct 自行处理改写与多路。
// 两阶段：向量和 BM25 各取候选，融合后按正文去重，再重排候选并截到 limit。
func (s *kbStoreImpl) Search(ctx context.Context, query string, kbID int64, limit int, filter KBFilter) (_ SearchOutcome, resultErr error) {
	started := time.Now()
	defer func() { metrics.Observe(metrics.Retrieval, started, resultErr) }()
	// 先校验库可见性，纯文本、精确标题和热缓存均不能跳过。
	useVector := s.vectorRetriever.Enabled()
	if s.articleSvc != nil {
		allowed, err := s.articleSvc.AllowsEmbedding(ctx, kbID)
		if err != nil {
			return SearchOutcome{}, err
		}
		useVector = useVector && allowed
	}
	if s.articleSvc != nil && filter.Type == "" && len(filter.Tags) == 0 {
		if title := agent.SourceLookupTitle(query); title != "" {
			article, ambiguous, err := s.articleSvc.PublishedByTitle(ctx, kbID, title)
			if err != nil {
				return SearchOutcome{}, err
			}
			// 精确指定的标题不能用相似文章代替，也不将查询提交给向量服务。
			prefix := fmt.Sprintf("source: kb_id=%d\nsource_answer: ", kbID)
			if ambiguous {
				return SearchOutcome{SourceAnswer: prefix + "同名文章不止一篇，无法确定来源。"}, nil
			}
			if article == nil {
				return SearchOutcome{SourceAnswer: prefix + "指定知识库中没有已发布的同名文章。"}, nil
			}
			result := agent.SourceLookupReceipt(query, kbID, article.ID, article.Content)
			if result == "" {
				result = prefix + "该文章没有可核验的来源清单。"
			}
			return SearchOutcome{SourceAnswer: result}, nil
		}
	}
	if limit <= 0 {
		limit = 5
	}
	// 两阶段候选池：retrievalK ≥ limit，给 rerank 足够候选以提升精度
	pool := s.retrievalK
	if pool < limit {
		pool = limit
	}
	// metadata 过滤条件（Type + Tags 硬过滤，下推两路检索器）
	metaFilter := rag.MetaFilter{ArticleType: filter.Type, Tags: filter.Tags}

	// 两路并行。已有关键词候选时，向量路超过等待时限可继续使用关键词结果。
	var (
		vecResults    []rag.RetrievalResult
		bm25Results   []rag.RetrievalResult
		vecErr, bmErr error
		vectorDone    chan vectorSearchResult
	)
	vectorCtx, cancelVector := context.WithCancel(ctx)
	defer cancelVector()
	if useVector {
		vectorDone = make(chan vectorSearchResult, 1)
		go func() {
			hits, err := s.vectorRetriever.RetrieveFiltered(vectorCtx, query, kbID, pool, metaFilter)
			vectorDone <- vectorSearchResult{hits, err}
		}()
	}
	if s.bm25Retriever != nil {
		keywordStarted := time.Now()
		bm25Results, bmErr = s.bm25Retriever.RetrieveFiltered(ctx, query, kbID, pool, metaFilter)
		metrics.Observe(metrics.RetrievalKeyword, keywordStarted, bmErr)
	}
	if vectorDone != nil {
		waitCtx := ctx
		if bmErr == nil && len(bm25Results) > 0 {
			var cancelWait context.CancelFunc
			waitCtx, cancelWait = context.WithDeadline(ctx, started.Add(s.vectorWait))
			defer cancelWait()
		}
		var result vectorSearchResult
		select {
		case result = <-vectorDone:
		case <-waitCtx.Done():
			// 时限与响应同时到达时优先使用已经返回的候选。
			select {
			case result = <-vectorDone:
			default:
				result.err = waitCtx.Err()
			}
		}
		vecResults, vecErr = result.hits, result.err
		cancelVector()
		metrics.Observe(metrics.RetrievalVector, started, vecErr)
	}
	if vecErr != nil {
		slog.Warn("向量检索失败，降级为 BM25-only", "kb_id", kbID, "error", vecErr)
	}
	if bmErr != nil {
		slog.Warn("BM25 检索失败，降级为向量-only", "kb_id", kbID, "error", bmErr)
	}
	if (vecErr != nil || bmErr != nil) &&
		(vectorDone == nil || vecErr != nil) && (s.bm25Retriever == nil || bmErr != nil) {
		metrics.ObserveRetrievalRoute(metrics.RetrievalFailed)
		return SearchOutcome{}, errors.Join(vecErr, bmErr)
	}

	// 先去重再限制候选池，相同正文只推理一次，保留 RRF 排名最高的来源。
	fused := rag.HybridFuseDistinct(vecResults, bm25Results, pool)
	if len(fused) == 0 {
		metrics.ObserveRetrievalRoute(metrics.RetrievalEmpty)
		empty := bmErr == nil && s.bm25Retriever != nil && filter.Type == "" && len(filter.Tags) == 0 && s.bm25Retriever.EmptySnapshot(kbID)
		return SearchOutcome{EmptySnapshot: empty}, nil
	}
	switch {
	case len(vecResults) == 0:
		metrics.ObserveRetrievalRoute(metrics.RetrievalKeywordOnly)
	case len(bm25Results) == 0:
		metrics.ObserveRetrievalRoute(metrics.RetrievalVectorOnly)
	default:
		metrics.ObserveRetrievalRoute(metrics.RetrievalHybrid)
	}

	// cross-encoder rerank（全池；reranker 为 nil 时 Rerank 透传）
	rerankStarted := time.Now()
	ranker := s.reranker
	if agent.LocalKnowledgeOnly(ctx, "") {
		ranker = nil
	}
	deduped, err := rag.Rerank(ctx, ranker, query, fused)
	if ranker != nil {
		metrics.Observe(metrics.RetrievalRerank, rerankStarted, err)
	}
	if err != nil {
		slog.Warn("rerank 失败，降级为 RRF 排序结果", "error", err)
	}
	// CRAG 充分性评估（在 sandwich/packing/截断前，基于完整排序结果）
	var verdict rag.Verdict
	if s.evaluator != nil && !agent.LocalKnowledgeOnly(ctx, "") {
		verdict, err = s.evaluator.Evaluate(ctx, query, deduped)
		if err != nil {
			slog.Warn("CRAG 评估失败，降级为无 verdict", "error", err)
			verdict = rag.Verdict{}
		}
	}

	// Context Packing：token 预算内贪心填充（最大化有效信息量）
	deduped = rag.PackContext(deduped, 2000)

	// 截到 limit（两阶段：rerank 全池后取 top N）
	if len(deduped) > limit {
		deduped = deduped[:limit]
	}
	deduped = rag.SandwichReorder(deduped)

	// 映射为 KBEntry
	entries := make([]KBEntry, 0, len(deduped))
	for _, r := range deduped {
		score := r.Score
		if r.RerankScore != nil {
			score = *r.RerankScore
		}
		entries = append(entries, KBEntry{
			FullBody: r.FullBody,
			Content:  r.Content,
			Score:    score,
			Source:   fmt.Sprintf("kb_id=%d article_id=%d", kbID, r.ArticleID),
		})
	}
	complete := bmErr == nil && s.bm25Retriever != nil && filter.Type == "" && len(filter.Tags) == 0 && s.bm25Retriever.CoversSnapshot(kbID, deduped)
	return SearchOutcome{Entries: entries, Verdict: verdict, CompleteSnapshot: complete}, nil
}

// Get 按 article_id 读完整文章 + frontmatter。
func (s *kbStoreImpl) Get(ctx context.Context, kbID int64, articleID int64) (*KBArticle, error) {
	if articleID <= 0 {
		return nil, fmt.Errorf("article_id is required")
	}
	articles, err := s.articleSvc.ReadPublishedBodies(ctx, kbID, []int64{articleID}, 0)
	if err != nil {
		return nil, err
	}
	if len(articles) == 0 {
		return nil, fmt.Errorf("所选知识库中没有该已发布文章")
	}
	article := toKBArticle(articles[0])
	return &article, nil
}

func toKBArticle(detail response.ArticleResponse) KBArticle {
	return KBArticle{
		Frontmatter: map[string]any{
			"title":      detail.Title,
			"status":     detail.StatusText,
			"article_id": detail.ID,
			"tags":       detail.Tags,
		},
		Content:  detail.Content,
		FilePath: detail.MinioPath,
	}
}

// GetBatch 批量读文章摘要（每篇截断到 maxChars）。
func (s *kbStoreImpl) GetBatch(ctx context.Context, kbID int64, articleIDs []int64, maxChars int) ([]KBArticle, error) {
	if len(articleIDs) == 0 {
		return nil, fmt.Errorf("article_ids is required")
	}
	if maxChars <= 0 {
		maxChars = 500
	}
	found, err := s.articleSvc.ReadPublishedBodies(ctx, kbID, articleIDs, maxChars)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]response.ArticleResponse, len(found))
	for _, article := range found {
		byID[article.ID] = article
	}
	// 查询只返回可见文章，工具按调用方给出的 ID 顺序输出。
	articles := make([]KBArticle, 0, len(found))
	for _, id := range articleIDs {
		if article, ok := byID[id]; ok {
			articles = append(articles, toKBArticle(article))
		}
	}
	return articles, nil
}

// List 分页列出文章标题（按 type/tags 过滤，返回列表 + 总数）。
func (s *kbStoreImpl) List(ctx context.Context, kbID int64, filter KBFilter, limit, offset int) ([]KBListItem, int, error) {
	if limit <= 0 {
		limit = 20
	}
	resp, err := s.articleSvc.ListPublishedCatalog(ctx, kbID, rag.MetaFilter{
		ArticleType: filter.Type, Tags: filter.Tags,
	}, limit, max(offset, 0))
	if err != nil {
		return nil, 0, err
	}
	items := make([]KBListItem, 0, len(resp.Articles))
	for _, a := range resp.Articles {
		articleType := a.ArticleType
		if articleType == "" {
			articleType = "guide"
		}
		items = append(items, KBListItem{
			ArticleID: a.ID,
			Slug:      slugify(a.Title),
			Title:     a.Title,
			Type:      articleType,
			Tags:      a.Tags,
		})
	}
	return items, int(resp.Total), nil
}

// CreateDraft 保存待管理员处理的调研草稿。
func (s *kbStoreImpl) CreateDraft(ctx context.Context, params KBCreateParams) (int64, error) {
	turnID, userID := agent.TurnIDFromCtx(ctx), agent.UserIDFromCtx(ctx)
	operationID, err := draftOperationID(params, turnID, userID)
	if err != nil {
		return 0, err
	}

	article, err := s.articleSvc.CreateAgentDraft(ctx, request.CreateArticleRequest{
		KBID:        params.KBID,
		Title:       params.Title,
		Content:     params.Content,
		ArticleType: params.Type,
		Tags:        params.Tags,
	}, userID, turnID, operationID)
	if err != nil {
		return 0, err
	}
	return article.ID, nil
}

// CommittedDraftID 使用写入时相同的内容标识查询凭证。
func (s *kbStoreImpl) CommittedDraftID(ctx context.Context, params KBCreateParams) (int64, error) {
	turnID, userID := agent.TurnIDFromCtx(ctx), agent.UserIDFromCtx(ctx)
	operationID, err := draftOperationID(params, turnID, userID)
	if err != nil {
		return 0, err
	}
	return s.articleSvc.AgentDraftArticleID(ctx, userID, turnID, operationID)
}

func draftOperationID(params KBCreateParams, turnID string, userID int64) (string, error) {
	params.Tags = append([]string(nil), params.Tags...)
	payload, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "%s:%d:", turnID, userID)
	hash.Write(payload)
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

// slugify 将标题转为 kebab-case slug（用于文件名与索引）。
func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonAlnum.ReplaceAllString(s, "-")
	s = multiDash.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

var (
	nonAlnum  = regexp.MustCompile(`[^a-z0-9]+`)
	multiDash = regexp.MustCompile(`-+`)
)

// =============================================================================
// 检索辅助函数
// =============================================================================
