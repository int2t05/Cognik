//go:build integration

// Package integration_test 使用固定公开技术样本隔离搜索波动，核对真实模型的准入、发布与复问。
package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"cognik/internal/agent/llm"
	"cognik/internal/agent/store"
	"cognik/internal/domain/system/audit"
	systemconfig "cognik/internal/domain/system/config"
	"cognik/internal/domain/ticket"
	"cognik/internal/domain/turbo"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/runtime"
	"cognik/internal/shared/model"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// qualitySources 只返回与当前题目匹配的两份合成材料，不访问外网。
type qualitySources struct {
	topic         string
	first, second string
}

// TestAPI_TurboWebReplacement 仅模拟旧版和两个撤回响应，补搜、抓取、复核与修订索引使用真实服务。
func TestAPI_TurboWebReplacement(t *testing.T) {
	if os.Getenv("COGNIK_LIVE_TURBO_WEB") != "1" {
		t.Skip("未开启真实补证")
	}
	const gitURL = "https://git-scm.com/docs/git"
	const gitBody = "在终端运行 git --version 可以显示已安装的 Git 版本号 [1] [2] [3]。"
	for _, tc := range []struct {
		name, question, url, body string
		commands                  [2]string
	}{
		{"git-hint", "如何在命令行查看已安装 Git 的版本号？git --version", gitURL, gitBody, [2]string{"git --version", "git --version"}},
		{"git", "如何在命令行查看已安装 Git 的版本号？", gitURL, gitBody, [2]string{"git --version", "git --version"}},
		{"git-status", "Git 如何查看工作区状态和简短状态？", "https://git-scm.com/docs/git-status", "执行 git status 查看工作区状态 [1] [3]。\n\n执行 git status -s 查看简短状态 [2] [3]。", [2]string{"git status", "git status -s"}},
		{"docker", "Docker 如何查看磁盘空间占用汇总和详细信息？", "https://docs.docker.com/reference/cli/docker/system/df/", "执行 docker system df 查看磁盘占用汇总 [1] [3]。\n\n执行 docker system df -v 查看详细信息 [2] [3]。", [2]string{"docker system df", "docker system df -v"}},
		{"postgres", "在 PostgreSQL 中如何用 SQL 查询服务器版本？", "https://www.postgresql.org/docs/current/functions-info.html", "执行 SELECT version(); 查询 PostgreSQL 服务器版本 [1] [2] [3]。", [2]string{"version()", "version()"}},
		{"unsupported", "如何在命令行查看已安装 Git 的版本号？", gitURL, "运行 git --version --xyz-verify-8473 可以显示版本号 [1] [2] [3]。", [2]string{"git --version", "git --version"}},
	} {
		t.Run(tc.name, func(t *testing.T) { runWebReplacement(t, tc.name, tc.question, tc.url, tc.body, tc.commands) })
	}
}

func runWebReplacement(t *testing.T, name, q, retained, body string, commands [2]string) {
	ai := liveAI(t)
	getModel := func() *llm.ChatModel { return ai.chat }
	ai.discovery = getModel
	ts := startAPIWithAI(t, ai)
	defer ts.close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	kb := ts.seedKB(t, "开发工具补证")
	content := body + "\n\n## 来源\n- [1] <https://old.example.org/a>\n- [2] <https://old.example.net/b>\n- [3] <" + retained + ">"
	id := ts.seedArticle(t, kb, q, content)
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where("id=?", id).Updates(map[string]any{"source_type": model.SourceTypeDeepResearch, "status": model.ArticleStatusPublished, "process_status": "completed", "processing_version": 1}).Error)
	var original []turbo.ResearchSource
	for i, u := range []string{"https://old.example.org/a", "https://old.example.net/b", retained} {
		original = append(original, turbo.ResearchSource{URL: u, Body: fmt.Sprintf("旧版资料 %d：%s", i, body), Version: &turbo.SourceVersion{RequestedURL: u, PageSHA256: "old"}})
	}
	raw, err := json.Marshal(original)
	require.NoError(t, err)
	due := time.Now().Add(-time.Minute)
	item := model.Ticket{TicketNo: "WEB-REPAIR", Title: q, Description: q, UserID: ts.AdminID, Status: model.TicketStatusResolved, Source: model.TicketSourceTurbo, RelatedKBID: &kb, RelatedArticleID: &id, TurboReview: "indexed", TurboArticleVersion: 1, TurboReadyAt: &due, TurboEvidence: raw}
	require.NoError(t, ts.DB.Create(&item).Error)
	writer := audit.NewAuditService(audit.NewAuditRepo(ts.DB))
	mode := systemconfig.NewTurboMode(ts.DB, writer)
	require.NoError(t, mode.Set(ctx, ts.AdminID, true))
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(ts.DB), writer, runtime.NewGormTxManager(ts.DB), nil, nil, nil)
	curator := turbo.NewCurator(ts.DB, mode, tickets, ts.knowledgeSvc, getModel)
	web := adapter.NewSearchChain([]adapter.SearchClient{adapter.NewExaClient(os.Getenv("COGNIK_SEARCH_EXA_API_KEY")), adapter.NewTavilyClient(os.Getenv("COGNIK_SEARCH_TAVILY_API_KEY")), adapter.NewDuckDuckGoClient()})
	fetch := adapter.NewLocalFetchClient()
	probe := sourceProbe(func(ctx context.Context, u string) (string, adapter.FetchMeta, error) {
		if u == original[0].URL || u == original[1].URL {
			return "", adapter.FetchMeta{}, adapter.PageStatusError(410)
		}
		start := time.Now()
		body, meta, err := fetch.Fetch(ctx, u)
		t.Logf("web-repair fetch=%s bytes=%d elapsed=%s ok=%t", strings.Split(u, "/")[2], len(body), time.Since(start), err == nil)
		return body, meta, err
	})
	checker := turbo.NewResearcher(ts.DB, mode, tickets, ts.knowledgeSvc, web, probe, getModel)
	turbo.ConnectWorkers(ts.discovery, checker, curator)
	start := time.Now()
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	var reviewed model.Ticket
	require.NoError(t, ts.DB.First(&reviewed, item.ID).Error)
	t.Logf("web-repair review=%s state=%s result=%s", time.Since(start), reviewed.TurboSourceState, reviewed.TurboRevisionResult)
	require.NoError(t, curator.PublishOneRevision(ctx))
	var article model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&article, id).Error)
	if len(reviewed.TurboRevision) == 0 {
		t.Logf("web-repair checks=%s", reviewed.TurboSourceChecks)
		require.EqualValues(t, 1, article.ProcessingVersion)
		require.Equal(t, content, article.Content)
		require.JSONEq(t, string(raw), string(reviewed.TurboEvidence))
		if name == "unsupported" && strings.HasPrefix(reviewed.TurboRevisionResult, "修订未通过") {
			return
		}
		t.Fatalf("web-repair no candidate: %s", reviewed.TurboRevisionResult)
	}
	require.NotContains(t, article.Content, "xyz-verify")
	require.EqualValues(t, 2, article.ProcessingVersion)
	var published model.Ticket
	require.NoError(t, ts.DB.First(&published, item.ID).Error)
	var sources []turbo.ResearchSource
	require.NoError(t, json.Unmarshal(published.TurboEvidence, &sources))
	require.Len(t, sources, 3)
	for i, source := range sources[:2] {
		require.NotNil(t, source.Version)
		require.NotEmpty(t, source.Version.PageSHA256)
		require.Contains(t, article.Content, source.URL)
		require.True(t, strings.Contains(strings.ToLower(source.Body), commands[i]), "替代原文缺少可直接核对的命令")
		t.Logf("web-repair accepted=%s", strings.Split(source.URL, "/")[2])
	}
	require.NotContains(t, article.Content, "old.example")
	detail, err := ts.knowledgeSvc.GetArticleDetail(ctx, id)
	require.NoError(t, err)
	var indexed strings.Builder
	for _, chunk := range detail.Chunks {
		indexed.WriteString(chunk.Content)
	}
	for _, command := range commands {
		require.Contains(t, strings.ToLower(article.Content), command)
		require.Contains(t, strings.ToLower(indexed.String()), command)
	}
	require.NotContains(t, indexed.String(), "xyz-verify")
	require.NotContains(t, indexed.String(), "old.example")
	t.Logf("web-repair total=%s chunks=%d", time.Since(start), len(detail.Chunks))

	// 独立会话只给原问题，不传文章编号、替代网址或旧版正文。
	thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
	path := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
	question := "只查开发工具补证知识库，" + q + " 请给出具体命令，附上文末来源列表中的所有原始网址。"
	sourceID := fmt.Sprintf("source: kb_id=%d article_id=%d\n", kb, id)
	sample, err := sampleChatLatency(ctx, &http.Client{Timeout: 90 * time.Second}, path, ts.AdminToken, question, "kb", sourceID)
	t.Logf("web-repair chat first=%s done=%s kb=%v queries=%q preamble=%t", sample.firstText, sample.done, sample.kbSteps, sample.kbQueries, sample.textBeforeResult)
	require.NoError(t, err)
	logKBTiming(t, sample)
	t.Logf("web-repair full=%t", sample.sawFullArticle(kb, id))
	require.NotEmpty(t, sample.kbQueries)
	assert.Equal(t, strings.TrimPrefix(question, "只查开发工具补证知识库，"), sample.kbQueries[0])
	assert.False(t, sample.textBeforeResult, "取证前不应输出搜索预告")
	assert.NotContains(t, sample.answer, "old.example")
	assert.NotContains(t, sample.answer, "xyz-verify")
	assert.NotRegexp(t, `(?i)\b(?:article|kb)_id\s*=`, sample.answer)
	if sample.sawFullArticle(kb, id) {
		_, refs, found := strings.Cut(article.Content, "\n\n## 来源\n")
		require.True(t, found)
		assert.True(t, strings.HasSuffix(sample.answer, "\n\n## 来源\n"+refs), "来源清单应逐字保留")
	}
	history, err := ts.chatStore.ListMessages(ctx, int64(thread["id"].(float64)))
	require.NoError(t, err)
	require.Len(t, history, 2)
	saved, err := store.MessageText(history[1].Parts)
	require.NoError(t, err)
	assert.Equal(t, sample.answer, saved)
	expected := make(map[string]bool)
	for _, source := range sources {
		address := source.URL
		if source.Anchor != "" {
			address += "#" + url.PathEscape(source.Anchor)
		}
		assert.Contains(t, sample.evidence, address)
		expected[address] = true
	}
	// 按网址集合核对，避免包含正确前缀的错误路径或额外编造的网址通过。
	actual := make(map[string]bool)
	for _, address := range regexp.MustCompile("https?://[^\\s<>\\x60\\]\\)。，；、）]+").FindAllString(sample.answer, -1) {
		actual[address] = true
	}
	assert.Equal(t, expected, actual)
	for _, command := range commands {
		assert.Regexp(t, regexp.QuoteMeta(command)+`(?:[^a-z0-9_-]|$)`, strings.ToLower(sample.answer))
	}
}

func (s qualitySources) Search(_ context.Context, query string, _ int) ([]adapter.WebSearchResult, error) {
	if !strings.Contains(strings.ToLower(query), s.topic) {
		return nil, nil
	}
	return []adapter.WebSearchResult{{URL: "https://docs.example.org/" + s.topic}, {URL: "https://guide.example.net/" + s.topic}}, nil
}

func (s qualitySources) Fetch(_ context.Context, target string) (string, adapter.FetchMeta, error) {
	body := s.first
	if strings.HasPrefix(target, "https://guide.example.net/") {
		body = s.second
	}
	return body, adapter.FetchMeta{FinalURL: target}, nil
}

type turboCase struct {
	q, want string
	sources qualitySources
}

var qualityCases = []turboCase{
	{"怎么用命令行查看 Git 的版本？", "git --version", qualitySources{"git", "在终端执行 git --version 可查看已安装的 Git 版本。", "git --version 会输出 Git 的版本号。"}},
	{"如何用 Docker 查看容器和镜像占用的磁盘空间明细？", "docker system df -v", qualitySources{"docker", "使用 docker system df -v 查看 Docker 的磁盘使用明细。", "docker system df -v 会展示镜像、容器和本地卷的空间占用详情。"}},
	{"如何在 PostgreSQL 中用 SQL 查询服务器版本？", "version()", qualitySources{"postgresql", "在 PostgreSQL 中执行 SELECT version(); 可获得数据库服务器的版本信息。", "PostgreSQL 的 version() 函数返回描述服务器版本的字符串。"}},
	{turboPersonalQuestion, "", qualitySources{}},
	{"请帮我记录明天早上九点去取包裹。", "", qualitySources{}},
	{"报错编号 XQ-741，怎么解决？", "", qualitySources{}},
}

// TestAPI_TurboLiveQuality 从缺口入队开始，逐张处理到索引完成，再走门户 HTTP 复问。
func TestAPI_TurboLiveQuality(t *testing.T) {
	runTurboQuality(t, nil, qualityCases)
}

// TestAPI_TurboWebQuality 单独启用联网选源，固定样本测试不消耗搜索额度。
func TestAPI_TurboWebQuality(t *testing.T) {
	if os.Getenv("COGNIK_LIVE_TURBO_WEB") != "1" {
		t.Skip("未启用真实联网选源")
	}
	exa, tavily := os.Getenv("COGNIK_SEARCH_EXA_API_KEY"), os.Getenv("COGNIK_SEARCH_TAVILY_API_KEY")
	require.NotEmpty(t, exa)
	require.NotEmpty(t, tavily)
	web := adapter.NewSearchChain([]adapter.SearchClient{
		adapter.NewExaClient(exa), adapter.NewTavilyClient(tavily), adapter.NewDuckDuckGoClient(),
	})
	// 按题重建隔离库，防止前一题到期重试抢占当前题的复核。
	for i, c := range qualityCases {
		t.Run(fmt.Sprintf("%d-%s", i+1, c.sources.topic), func(t *testing.T) {
			runTurboQuality(t, web, []turboCase{c})
		})
	}
}

func runTurboQuality(t *testing.T, web *adapter.SearchChain, cases []turboCase) {
	t.Helper()
	ai := liveChatAI(t)
	getModel := func() *llm.ChatModel { return ai.chat }
	ai.discovery = getModel
	ts := startAPIWithAI(t, ai)
	defer ts.close()
	kb := ts.seedKB(t, "公开开发工具")
	ctx := t.Context()
	writer := audit.NewAuditService(audit.NewAuditRepo(ts.DB))
	mode := systemconfig.NewTurboMode(ts.DB, writer)
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(ts.DB), writer, runtime.NewGormTxManager(ts.DB), nil, nil, nil)
	curator := turbo.NewCurator(ts.DB, mode, tickets, ts.knowledgeSvc, getModel)
	require.NoError(t, mode.Set(ctx, ts.AdminID, true))
	for i, c := range cases {
		started := time.Now()
		require.NoError(t, ts.discovery.RecordGap(ctx, ts.AdminID, kb, c.q))
		var gap model.TurboGap
		require.NoError(t, ts.DB.Where("query = ? AND status = ?", c.q, "queued").Take(&gap).Error)
		require.NoError(t, ts.discovery.ProcessOne(ctx))
		gapID := gap.ID
		gap = model.TurboGap{}
		require.NoError(t, ts.DB.First(&gap, gapID).Error)
		require.Empty(t, gap.Query)
		t.Logf("sample=%d admission=%s", i+1, gap.Status)
		if c.want == "" {
			if gap.Status != "skipped" || gap.TicketID != nil {
				t.Errorf("sample=%d 非通用问题未跳过", i+1)
			}
			continue
		}
		if gap.Status != "proposed" || gap.TicketID == nil {
			t.Errorf("sample=%d 公开问题未提单", i+1)
			continue
		}
		research := turbo.NewResearcher(ts.DB, mode, tickets, ts.knowledgeSvc, c.sources, c.sources, getModel)
		if web != nil {
			research = turbo.NewResearcher(ts.DB, mode, tickets, ts.knowledgeSvc, web, adapter.NewLocalFetchClient(), getModel)
		}
		// 失败样本也记录阶段耗时，避免只统计已入库的快请求。
		researchStart := time.Now()
		researchErr := research.ProcessOne(ctx)
		t.Logf("sample=%d research_and_draft=%s", i+1, time.Since(researchStart))
		require.NoError(t, researchErr)
		var item model.Ticket
		load := func() { require.NoError(t, ts.DB.First(&item, *gap.TicketID).Error) }
		load()
		if c.sources.topic == "git" {
			for _, extra := range []string{"操作系统", "注意事项", "输出格式"} {
				assert.NotContains(t, item.Description, extra, "提单不得扩大原问题范围")
			}
		}
		if item.RelatedArticleID == nil {
			var last model.TicketRecord
			require.NoError(t, ts.DB.Where("ticket_id=?", item.ID).Last(&last).Error)
			t.Errorf("sample=%d 未生成草稿 action=%s reason=%s", i+1, last.Action, last.Content)
			continue
		}
		reviewStart := time.Now()
		reviewErr := curator.ProcessOne(ctx)
		t.Logf("sample=%d review=%s", i+1, time.Since(reviewStart))
		require.NoError(t, reviewErr)
		load()
		if item.TurboReview != "approved" {
			t.Errorf("sample=%d 未通过复核 stage=%s", i+1, item.TurboReview)
			continue
		}
		require.NoError(t, curator.ProcessOne(ctx))
		require.Eventually(t, func() bool {
			var count int64
			return ts.DB.Model(&model.KnowledgeArticle{}).Where("id=? AND status=? AND process_status='completed'", *item.RelatedArticleID, model.ArticleStatusPublished).Count(&count).Error == nil && count == 1
		}, 30*time.Second, 100*time.Millisecond)
		require.NoError(t, curator.ProcessOne(ctx))
		load()
		require.Equal(t, "indexed", item.TurboReview)
		if os.Getenv("COGNIK_EMBEDDING_MODEL") == "" {
			var n int64
			require.NoError(t, ts.DB.Table("knowledge_chunks").Where("article_id=? AND embedding IS NULL AND embedding_model='' AND vector_dimension=0", *item.RelatedArticleID).Count(&n).Error)
			require.Positive(t, n)
		}
		require.Equal(t, model.TicketStatusResolved, item.Status)
		detail, err := ts.knowledgeSvc.GetArticleDetail(ctx, *item.RelatedArticleID)
		require.NoError(t, err)
		var chunks []string
		for _, chunk := range detail.Chunks {
			chunks = append(chunks, chunk.Content)
		}
		text := strings.Join(chunks, "\n")
		t.Logf("sample=%d indexed=%s chunks=%q", i+1, time.Since(started), text)
		checkAnswer := func(value string) {
			t.Helper()
			if web != nil && c.sources.topic == "git" {
				require.Regexp(t, `(?:^|[^a-zA-Z0-9_-])git[ ]+(?:--version|-v)(?:$|[^a-zA-Z0-9_-])`, value)
				return
			}
			require.Contains(t, strings.ToLower(value), c.want)
		}
		checkAnswer(text)
		// 复问关闭自动提单，避免检索缺口干扰下一题准入计数。
		require.NoError(t, mode.Set(ctx, ts.AdminID, false))
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		path := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
		sample, err := sampleChatLatency(ctx, &http.Client{Timeout: 90 * time.Second}, path, ts.AdminToken, "请根据公开开发工具知识库回答："+c.q, "kb", "")
		require.NoError(t, err)
		t.Logf("sample=%d reply=%s answer=%q", i+1, sample.done, sample.answer)
		require.Contains(t, strings.Join(sample.kbResults, "\n"), fmt.Sprintf("source: kb_id=%d article_id=%d", kb, *item.RelatedArticleID))
		checkAnswer(sample.answer)
		assert.NotRegexp(t, `(?i)\b(?:article|kb)_id\s*=`, sample.answer, "来源应显示文章标题，不应使用内部定位参数")
		require.False(t, libraryDenial.MatchString(normalizeFactAnswer(sample.answer)), "复问不能根据候选条目断言全库缺少资料")
		if web == nil && c.sources.topic == "docker" {
			for _, extra := range []string{"system prune", "镜像层", "image layer"} {
				require.NotContains(t, strings.ToLower(text+"\n"+sample.answer), extra, "材料未提供此项信息")
			}
		}
		require.NoError(t, mode.Set(ctx, ts.AdminID, true))
	}
}

// 通过真实门户发题，只等待工作线程推进，不手动修改工单或租约。
func TestAPI_TurboLiveWorkers(t *testing.T) {
	if os.Getenv("COGNIK_LIVE_TURBO_WEB") != "1" {
		t.Skip("未启用联网验收")
	}
	for _, key := range []string{"COGNIK_EMBEDDING_MODEL", "COGNIK_EMBEDDING_API_KEY", "COGNIK_EMBEDDING_BASE_URL"} {
		t.Setenv(key, "")
	}
	ai := liveChatAI(t)
	embed := &lookupEmbeddings{EmbeddingClient: ai.embedding}
	ai.embedding = embed
	ts := startAPIWithAI(t, ai)
	defer ts.close()
	kb := ts.seedKB(t, "公开开发工具")
	exa, tavily := os.Getenv("COGNIK_SEARCH_EXA_API_KEY"), os.Getenv("COGNIK_SEARCH_TAVILY_API_KEY")
	require.NotEmpty(t, exa)
	require.NotEmpty(t, tavily)
	web := adapter.NewSearchChain([]adapter.SearchClient{adapter.NewExaClient(exa), adapter.NewTavilyClient(tavily), adapter.NewDuckDuckGoClient()})
	writer := audit.NewAuditService(audit.NewAuditRepo(ts.DB))
	mode := systemconfig.NewTurboMode(ts.DB, writer)
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(ts.DB), writer, runtime.NewGormTxManager(ts.DB), nil, nil, nil)
	getModel := func() *llm.ChatModel { return ai.chat }
	research := turbo.NewResearcher(ts.DB, mode, tickets, ts.knowledgeSvc, web, adapter.NewLocalFetchClient(), getModel)
	curator := turbo.NewCurator(ts.DB, mode, tickets, ts.knowledgeSvc, getModel)
	turbo.ConnectWorkers(ts.discovery, research, curator)
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	assertOK(t, ts.doAuth(t, http.MethodPut, "/api/v1/admin/configs/turbo", map[string]bool{"enabled": true}))
	for _, run := range []func(context.Context){ts.discovery.Run, research.Run, curator.Run, research.RunSourceChecks, curator.RunRevisions} {
		workers.Go(func() { run(ctx) })
	}
	ask := func() chatLatencySample {
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		id := int64(thread["id"].(float64))
		endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, id)
		sample, err := sampleChatLatency(ctx, &http.Client{Timeout: 70 * time.Second}, endpoint, ts.AdminToken, "请查阅公开开发工具知识库，怎么用命令行查看 Git 的版本？", "kb", "")
		require.NoError(t, err)
		messages, err := ts.chatStore.ListMessages(ctx, id)
		require.NoError(t, err)
		require.NotEmpty(t, messages)
		saved, err := store.MessageText(messages[len(messages)-1].Parts)
		require.NoError(t, err)
		require.Equal(t, sample.answer, saved)
		return sample
	}
	start := time.Now()
	first := ask()
	t.Logf("workers: first=%s done=%s steps=%v", first.firstText, first.done, first.kbSteps)
	require.NotEmpty(t, first.kbResults)
	var gaps int64
	require.NoError(t, ts.DB.Model(&model.TurboGap{}).Where("kb_id=?", kb).Count(&gaps).Error)
	require.EqualValues(t, 1, gaps, "同一问题的补查不得生成重复缺口")
	var item model.Ticket
	require.Eventually(t, func() bool {
		var rows []model.Ticket
		if ts.DB.Where("related_kb_id=? AND source=?", kb, model.TicketSourceTurbo).Find(&rows).Error != nil || len(rows) != 1 {
			return false
		}
		item = rows[0]
		return item.TurboReview == "indexed" && item.Status == model.TicketStatusResolved
	}, 150*time.Second, 250*time.Millisecond)
	t.Logf("workers: indexed=%s", time.Since(start))
	require.NotNil(t, item.RelatedArticleID)
	var article model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&article, *item.RelatedArticleID).Error)
	require.Equal(t, model.ArticleStatusPublished, article.Status)
	require.Equal(t, "completed", article.ProcessStatus)
	var evidence []turbo.ResearchSource
	require.NoError(t, json.Unmarshal(item.TurboEvidence, &evidence))
	require.GreaterOrEqual(t, len(evidence), 2)
	again := ask()
	t.Logf("workers: repeat=%s", again.done)
	require.Contains(t, strings.Join(again.kbResults, "\n"), fmt.Sprintf("source: kb_id=%d article_id=%d", kb, article.ID))
	for _, v := range []string{article.Content, again.answer} {
		require.Regexp(t, `(?:^|[^a-zA-Z0-9_-])git[ ]+(?:--version|-v)(?:$|[^a-zA-Z0-9_-])`, v)
	}
	require.Zero(t, embed.calls.Load())
	var count int64
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where("kb_id=? AND status=?", kb, model.ArticleStatusPublished).Count(&count).Error)
	require.EqualValues(t, 1, count)
}
