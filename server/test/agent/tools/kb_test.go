package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/tools"
	"cognik/internal/domain/knowledge"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/metrics"
	"cognik/internal/rag"
	"cognik/internal/shared/model"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type kbSearchSegmenter struct{}

func (kbSearchSegmenter) Segment(text string) []string { return strings.Fields(text) }
func (kbSearchSegmenter) Close()                       {}

type kbSearchEmbedder struct{}

func (kbSearchEmbedder) CreateEmbeddings(context.Context, adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
	return &adapter.EmbeddingResponse{Embeddings: [][]float32{{1}}, Dimension: 1}, nil
}

// 同一个循环连续处理受限和公开问题，直接检查模型请求中的工具清单。
func TestQuestionScopeFiltersModelToolsPerTurn(t *testing.T) {
	requests := make(chan []string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Tools []struct{ Function struct{ Name string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "无法解析模型请求", http.StatusBadRequest)
			return
		}
		var names []string
		for _, tool := range input.Tools {
			names = append(names, tool.Function.Name)
		}
		requests <- names
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"完成"}}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	chat := llm.NewChatModel(llm.ChatModelConfig{BaseURL: srv.URL, Model: "fixture"})
	registry := agent.NewToolRegistry()
	probe := &queryProbe{}
	registry.Register(tools.NewKBTool(probe))
	registry.Register(tools.NewWebSearchTool(nil, time.Second))
	registry.Register(tools.NewWebFetchTool(nil, 1024, time.Second))
	catalog := agent.WithKnowledgeCatalog(func(context.Context) ([]model.KnowledgeBase, error) {
		return []model.KnowledgeBase{{ID: 1, Name: "开发工具"}, {ID: 2, Name: "开发工具补证"}}, nil
	})
	loop := agent.NewLoop(func() *llm.ChatModel { return chat }, registry, nil, 2, 1, "", catalog)
	for _, tc := range []struct {
		query  string
		want   []string
		search string
	}{
		{"仅查库，如何归档？", []string{"kb"}, ""},
		{"只查开发工具补证知识库，如何归档？", []string{"kb"}, "如何归档？"},
		{"请检索开发工具：如何归档？", []string{"kb", "web_search", "web_fetch"}, "如何归档？"},
		{"只查开发工具，如何归档？", []string{"kb", "web_search", "web_fetch"}, ""},
		{"仅查开发工具和开发工具补证知识库，如何归档？", []string{"kb"}, ""},
		{"查阅公开归档规范", []string{"kb", "web_search", "web_fetch"}, ""},
	} {
		probe.query = ""
		ctx := agent.WithQuestionScope(t.Context(), tc.query)
		_, err := loop.Run(ctx, []*llm.Message{llm.UserMessage(tc.query)}, func(agent.AgentEvent) {})
		require.NoError(t, err)
		require.Len(t, requests, 1)
		require.ElementsMatch(t, tc.want, <-requests)
		require.Equal(t, tc.search, probe.query)
	}
}

type kbSlowEmbedder struct{ cancelled atomic.Bool }

func (c *kbSlowEmbedder) CreateEmbeddings(ctx context.Context, req adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		c.cancelled.Store(true)
		return nil, ctx.Err()
	case <-timer.C:
		return kbSearchEmbedder{}.CreateEmbeddings(ctx, req)
	}
}

func TestKBSearchReturnsKeywordResultsWhenVectorIsSlow(t *testing.T) {
	for _, sample := range []struct {
		name, keywords, want string
		wait                 time.Duration
		cancelVector         bool
	}{
		{"关键词已命中", "shared keyword", "shared keyword", 3 * time.Second, true},
		{"关键词无命中", "other topic", "shared duplicate", 8 * time.Second, false},
	} {
		t.Run(sample.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bm25 := rag.NewBM25Retriever(kbSearchSegmenter{}, 0)
				bm25.BuildIndex(1, []rag.BM25Document{{ChunkID: 4, ArticleID: 4, Content: sample.keywords}})
				provider := &kbSlowEmbedder{}
				encoder := rag.NewEmbedder(provider, 1)
				store := tools.NewKBStoreImpl(rag.NewVectorRetriever(encoder, kbSearchVectorStore{}), bm25, nil, nil, 3, nil)
				route := `cognik_retrieval_routes_total{route="vector_only"} `
				if sample.cancelVector {
					route = `cognik_retrieval_routes_total{route="keyword_only"} `
				}
				timeout := `cognik_operation_timeouts_total{operation="retrieval_vector"} `
				routesBefore, timeoutsBefore := kbMetric(t, route), kbMetric(t, timeout)
				started := time.Now()
				outcome, err := store.Search(t.Context(), "shared", 1, 1, tools.KBFilter{})
				require.NoError(t, err)
				require.Len(t, outcome.Entries, 1)
				require.Equal(t, sample.want, outcome.Entries[0].Content)
				require.Equal(t, sample.wait, time.Since(started))
				synctest.Wait()
				require.Equal(t, sample.cancelVector, provider.cancelled.Load())
				require.Equal(t, routesBefore+1, kbMetric(t, route))
				if sample.cancelVector {
					timeoutsBefore++
				}
				require.Equal(t, timeoutsBefore, kbMetric(t, timeout))
			})
		})
	}
}

// kbMetric 从真实抓取处理器读取固定标签计数。
func kbMetric(t *testing.T, series string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	recorder := httptest.NewRecorder()
	metrics.Handler("fixture").ServeHTTP(recorder, req)
	require.Equal(t, http.StatusOK, recorder.Code)
	for line := range strings.SplitSeq(recorder.Body.String(), "\n") {
		if raw, ok := strings.CutPrefix(line, series); ok {
			count, err := strconv.Atoi(raw)
			require.NoError(t, err)
			return count
		}
	}
	t.Fatalf("未找到指标 %s", series)
	return 0
}

type kbSearchVectorStore struct{ adapter.VectorStore }

func (kbSearchVectorStore) CosineSearchFiltered(context.Context, int64, []float32, int, adapter.VectorSearchFilter) ([]adapter.SearchResult, error) {
	return []adapter.SearchResult{
		{ChunkID: 1, ArticleID: 1, Content: "shared duplicate"},
		{ChunkID: 2, ArticleID: 2, Content: "shared duplicate"},
		{ChunkID: 3, ArticleID: 3, Content: "shared vector"},
	}, nil
}

type kbSearchReranker struct{ passages []adapter.RerankPassage }

func (r *kbSearchReranker) Rerank(_ context.Context, _ string, passages []adapter.RerankPassage) (*adapter.RerankResult, error) {
	r.passages = passages
	return &adapter.RerankResult{Order: []int{2, 1, 0}, Scores: []float64{0.9, 0.8, 0.7}}, nil
}

// 两路的重复正文不占重排名额，也不覆盖融合排名最高的来源。
func TestKBSearchReranksDistinctPassages(t *testing.T) {
	bm25 := rag.NewBM25Retriever(kbSearchSegmenter{}, 0)
	bm25.BuildIndex(1, []rag.BM25Document{
		{ChunkID: 1, ArticleID: 1, Content: "shared duplicate"},
		{ChunkID: 2, ArticleID: 2, Content: "shared duplicate"},
		{ChunkID: 4, ArticleID: 4, Content: "shared keyword"},
	})
	encoder := rag.NewEmbedder(kbSearchEmbedder{}, 1)
	rr := &kbSearchReranker{}
	store := tools.NewKBStoreImpl(rag.NewVectorRetriever(encoder, kbSearchVectorStore{}), bm25, rr, nil, 3, nil)
	outcome, err := store.Search(t.Context(), "shared", 1, 3, tools.KBFilter{})
	require.NoError(t, err)
	require.Equal(t, []adapter.RerankPassage{
		{ID: 0, Text: "shared duplicate"}, {ID: 1, Text: "shared vector"}, {ID: 2, Text: "shared keyword"},
	}, rr.passages)
	require.Len(t, outcome.Entries, 3)
	require.Contains(t, outcome.Entries[0].Source, "article_id=4")
	for _, entry := range outcome.Entries {
		if entry.Content == "shared duplicate" {
			require.Contains(t, entry.Source, "article_id=1")
		}
	}
}

// 全文标记必须位于正文之后，以免历史截断只留下标记和前半段正文。
func TestKBSearchBodyCoverage(t *testing.T) {
	for _, tc := range []struct {
		name string
		full bool
		size int
		want string
	}{
		{"完整正文", true, 350, "full_article"},
		{"上下文截断全文", true, 850, "full_article"},
		{"普通分块", false, 350, "passage"},
		{"超出检索预算", true, 2200, "passage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bm25 := rag.NewBM25Retriever(kbSearchSegmenter{}, 0)
			body := "lookup " + strings.Repeat("甲", tc.size) + "乙"
			bm25.BuildIndex(1, []rag.BM25Document{{ChunkID: 1, ArticleID: 1, Content: body, FullBody: tc.full}})
			store := tools.NewKBStoreImpl(nil, bm25, nil, nil, 5, rag.NewThresholdEvaluator(0.4, 0.7))
			result, err := tools.NewKBTool(store).Call(t.Context(), `{"action":"search","kb_id":1,"query":"lookup"}`, nil)
			require.NoError(t, err)
			require.Contains(t, result, "[sufficiency: ambiguous] 已召回候选")
			require.NotContains(t, result, "refine the query")
			require.Contains(t, result, "coverage="+tc.want)
			require.Equal(t, tc.want == "full_article", strings.HasSuffix(result, agent.CompleteSnapshotNote))
			// 模型看到的回执可能短于工具原始输出，截断后仍需定位原文。
			turn := agent.NewCompressor(10000).NewTurn()
			visible := turn.Compress(t.Context(), []*llm.Message{llm.ToolMessage(result, "search")})[0].Content
			require.Contains(t, visible, "source: kb_id=1 article_id=1")
			if tc.size == 850 {
				require.Contains(t, visible, "tool result budget 截断")
				require.NotContains(t, visible, "coverage=full_article")
				require.NotContains(t, visible, "index_snapshot_complete")
			}
			if tc.size > 2000 {
				require.NotContains(t, result, "乙")
			} else {
				require.Contains(t, result, "乙\n    coverage="+tc.want)
			}
			require.NotContains(t, result[:min(200, len(result))], "coverage=full_article")
		})
	}
}

type pagedKB struct {
	tools.KBStore
	body string
}

func (s *pagedKB) Get(context.Context, int64, int64) (*tools.KBArticle, error) {
	return &tools.KBArticle{Content: s.body, Frontmatter: map[string]any{"title": "园区", "article_id": 9}}, nil
}

// 长文分页必须完整保留中文、文末规则并拒绝拼接不同版本。
func TestKBArticlePages(t *testing.T) {
	store := &pagedKB{body: strings.Repeat("布展📦", 900) + "尾款为13元"}
	tool := tools.NewKBTool(store)
	get := func(kb int, cursor string) (string, error) {
		return tool.Call(t.Context(), fmt.Sprintf(`{"action":"get","kb_id":%d,"article_id":9,"cursor":%q}`, kb, cursor), nil)
	}
	var full strings.Builder
	var cursor, first string
	for i := 0; i < 8 && cursor != "end"; i++ {
		page, err := get(1, cursor)
		require.NoError(t, err)
		require.LessOrEqual(t, len(page), agent.ToolResultBytes)
		require.NotContains(t, page, "�")
		header, body, ok := strings.Cut(page, "\n")
		require.True(t, ok)
		cursor = strings.TrimPrefix(header, "next_cursor=")
		if i == 0 {
			first = cursor
		}
		full.WriteString(body)
	}
	require.Equal(t, "end", cursor)
	require.Equal(t, "---\narticle_id: 9\ntitle: 园区\n---\n\n"+store.body, full.String())
	_, err := get(2, first)
	require.Error(t, err)
	store.body = strings.Replace(store.body, "13元", "15元", 1)
	_, err = get(1, first)
	require.ErrorContains(t, err, "已更新")
}

func TestKBSourceLookupScope(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.KnowledgeArticle{}))
	svc := knowledge.NewKnowledgeService(knowledge.NewKnowledgeRepo(db))
	tool := tools.NewKBTool(tools.NewKBStoreImpl(nil, nil, nil, svc, 0, nil))
	add := func(kb int64, title, path string) int64 {
		a := model.KnowledgeArticle{KBID: kb, Title: title, Content: "说明\n\n## 来源\n- [1] <https://example.org/" + path + ">", Status: model.ArticleStatusPublished}
		require.NoError(t, db.Create(&a).Error)
		return a.ID
	}
	check := func(want string) {
		t.Helper()
		got, err := tool.Call(t.Context(), `{"action":"search","kb_id":1,"query":"《手册》来源[1]网址"}`, nil)
		require.NoError(t, err)
		require.True(t, strings.HasSuffix(got, "\nsource_answer: "+want), got)
	}
	add(2, "手册", "other")
	add(1, "手册补充", "extra")
	const missing = "指定知识库中没有已发布的同名文章。"
	check(missing)
	id := add(1, "手册", "current")
	check("https://example.org/current")
	add(1, "手册", "next")
	check("同名文章不止一篇，无法确定来源。")
	require.NoError(t, db.Model(&model.KnowledgeArticle{}).Where("id = ?", id).Update("status", model.ArticleStatusDisabled).Error)
	check("https://example.org/next")
	require.NoError(t, db.Model(&model.KnowledgeArticle{}).Where("kb_id = ?", 1).Update("status", model.ArticleStatusDraft).Error)
	check(missing)
}

// 对话写回只能生成草稿，按文章 ID 读取也必须遵守发布状态和知识库范围。
func TestKBToolRequiresReview(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.KnowledgeBase{}, &model.KnowledgeArticle{}, &model.KnowledgeChunk{}, &model.AgentDraftReceipt{}))

	base := model.KnowledgeBase{Name: "调研库", RAGWorkspaceSlug: "research"}
	require.NoError(t, db.Create(&base).Error)
	service := knowledge.NewKnowledgeService(knowledge.NewKnowledgeRepo(db))
	tool := tools.NewKBTool(tools.NewKBStoreImpl(nil, nil, nil, service, 0, nil))

	args := fmt.Sprintf(`{"action":"create","kb_id":%d,"title":"调研草稿","content":"待审核正文","type":"guide"}`, base.ID)
	_, err = tool.Call(t.Context(), args, nil)
	require.ErrorContains(t, err, "缺少有效的草稿写入凭证")
	ctx := agent.WithTurnID(agent.WithUserID(t.Context(), 1), uuid.NewString())
	result, err := tool.Call(ctx, args, nil)
	require.NoError(t, err)
	require.Contains(t, result, "等待人工审核和发布")

	var article model.KnowledgeArticle
	require.NoError(t, db.Where("kb_id = ?", base.ID).First(&article).Error)
	require.EqualValues(t, model.ArticleStatusDraft, article.Status)
	require.EqualValues(t, model.SourceTypeDeepResearch, article.SourceType)
	require.Equal(t, "待审核正文", article.Content)
	require.Contains(t, result, fmt.Sprintf("article_id: %d", article.ID))

	call := func(action string, kbID int64) (string, error) {
		return tool.Call(t.Context(), fmt.Sprintf(
			`{"action":%q,"kb_id":%d,"article_id":%d}`, action, kbID, article.ID), nil)
	}
	_, err = call("get", base.ID)
	require.Error(t, err)
	for _, action := range []string{"update", "delete"} {
		_, err := call(action, base.ID)
		require.ErrorContains(t, err, "unknown action")
	}

	// 设置已发布记录，独立验证读取边界，无需调用外部 Embedding 服务。
	require.NoError(t, db.Model(&article).Update("status", model.ArticleStatusPublished).Error)
	_, err = call("get", base.ID+1)
	require.Error(t, err)
	result, err = call("get", base.ID)
	require.NoError(t, err)
	require.Contains(t, result, article.Content)
}

// queryProbe 记录存储层实际接收的查询。
type queryProbe struct {
	tools.KBStore
	query string
}

func (p *queryProbe) Search(_ context.Context, q string, _ int64, _ int, _ tools.KBFilter) (tools.SearchOutcome, error) {
	p.query = q
	return tools.SearchOutcome{}, nil
}

func TestKBSearchTrimsQueryBeforeRetrievalAndGap(t *testing.T) {
	probe := &queryProbe{}
	var gap string
	ctx := agent.WithKnowledgeGapRecorder(t.Context(), func(_ context.Context, _, _ int64, q string) error { gap = q; return nil })
	_, err := tools.NewKBTool(probe).Call(ctx, `{"action":"search","kb_id":1,"query":"  归档  周期  "}`, nil)
	require.NoError(t, err)
	require.Equal(t, "归档  周期", probe.query)
	require.Equal(t, probe.query, gap)
}

// 模型把原问题缩写成普通关键词后，子任务仍可查库，但不能联网或提交公开调研。
func TestLocalKnowledgeScopeSurvivesRewrite(t *testing.T) {
	parent := agent.WithKnowledgeGapRecorder(t.Context(), func(context.Context, int64, int64, string) error {
		t.Fatal("本地检索不应提交公开调研")
		return nil
	})
	for _, question := range []string{
		"别联网，查一下归档政策", "请勿使用外部搜索，如何归档？", "不要在网上查，归档怎么做？", "仅限本地检索，归档要求", "Do not use the internet for this request", "Don't search online", "Use the knowledge base only",
		"我们内部的审批入口在哪？", "怎么提交我的报销单？", "去哪里查工资条？", "如何申请年假？",
		"只查公司知识库，如何归档？", "不要联网，请查归档办法", "我们部门的归档要求", "我司内部流程", "our company policy", "http://[fd00::1]",
		"我的报销单谁审批？", "差旅报销找谁签字？", "工资条在哪里查？", "咱们的请假流程是什么？",
		"只查开发工具补证知识库，Git 如何查看版本？", "仅根据「部门手册」知识库回答", "只在 HR 知识库里搜索",
	} {
		ctx := agent.WithQuestionScope(parent, question)
		ctx = agent.WithQuestionScope(ctx, "归档")
		probe := &queryProbe{}
		_, err := tools.NewKBTool(probe).Call(ctx, `{"action":"search","kb_id":1,"query":"归档"}`, nil)
		require.NoError(t, err)
		require.Equal(t, "归档", probe.query)
		_, err = tools.NewWebSearchTool(nil, time.Second).Call(ctx, `{"query":"归档"}`, nil)
		require.ErrorContains(t, err, "请勿联网")
		_, err = tools.NewWebFetchTool(nil, 1024, time.Second).Call(ctx, `{"url":"https://example.org"}`, nil)
		require.ErrorContains(t, err, "请勿联网")
	}
	for _, q := range []string{"如何申请年假补贴的公开政策？", "申请年假的国家规定", "如何申请 GitHub 教育优惠？", "如何查询公开招标采购信息？", "How do I use the internet offline?"} {
		require.False(t, agent.LocalKnowledgeOnly(parent, q), q)
	}
	require.False(t, agent.LocalKnowledgeOnly(parent, "Docker 如何查看容器磁盘占用？"))
	require.False(t, agent.LocalKnowledgeOnly(parent, "差旅报销的国家税务规定有哪些？"))
	require.False(t, agent.LocalKnowledgeOnly(parent, "如何设计工资条模板？"))
	require.False(t, agent.LocalKnowledgeOnly(parent, "只查 Git 官网，知识库里的记录过时了"))
	require.True(t, agent.LocalKnowledgeOnly(parent, "公司内部报销流程"))
}
