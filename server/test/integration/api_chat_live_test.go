//go:build integration

// Package integration_test 用虚构制度逐题核对本轮召回证据和真实模型回答。
package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/store"
	"cognik/internal/agent/tools"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/metrics"
	"cognik/internal/rag"
	"github.com/stretchr/testify/require"
)

// liveAI 仅在显式开启的隔离数据库中使用真实模型。
func liveAI(t *testing.T) apiTestAI {
	t.Helper()
	ai := liveChatAI(t)
	for _, key := range []string{"COGNIK_EMBEDDING_BASE_URL", "COGNIK_EMBEDDING_MODEL"} {
		require.NotEmpty(t, os.Getenv(key), key)
	}
	return ai
}

func liveChatAI(t *testing.T) apiTestAI {
	t.Helper()
	if os.Getenv("COGNIK_LIVE_ANSWERS") != "1" {
		t.Skip("未启用真实问答验收")
	}
	require.True(t, strings.HasPrefix(os.Getenv("COGNIK_API_TEST_DB"), "cognik_answers_"))
	require.Equal(t, "1536", os.Getenv("COGNIK_EMBEDDING_DIMENSION"))
	for _, key := range []string{"COGNIK_LLM_BASE_URL", "COGNIK_LLM_MODEL"} {
		require.NotEmpty(t, os.Getenv(key), key)
	}
	seg := rag.NewGseSegmenter()
	require.True(t, seg.Loaded())
	t.Cleanup(seg.Close)
	return apiTestAI{
		chat:      llm.NewChatModel(llm.ChatModelConfig{BaseURL: os.Getenv("COGNIK_LLM_BASE_URL"), Model: os.Getenv("COGNIK_LLM_MODEL"), APIKey: os.Getenv("COGNIK_LLM_API_KEY"), Timeout: 45 * time.Second}),
		embedding: adapter.NewOpenAIEmbeddingClient(os.Getenv("COGNIK_EMBEDDING_BASE_URL"), os.Getenv("COGNIK_EMBEDDING_API_KEY"), os.Getenv("COGNIK_EMBEDDING_MODEL"), 1536, 10*time.Second),
		segmenter: seg,
	}
}

func livePublisher(t *testing.T, ts *apiTestServer) (int64, func(int64, string, string) int64) {
	t.Helper()
	kb := ts.seedKB(t, "星屿园区制度")
	return kb, func(id int64, title, body string) int64 {
		t.Helper()
		if id == 0 {
			id = ts.seedArticle(t, kb, title, body)
		} else {
			assertOK(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/disable", id), nil))
			assertOK(t, ts.doAuth(t, http.MethodPut, fmt.Sprintf("/api/v1/admin/articles/%d", id), map[string]any{"title": title, "content": body, "article_type": "guide"}))
		}
		path := fmt.Sprintf("/api/v1/admin/articles/%d", id)
		assertOK(t, ts.doAuth(t, http.MethodPost, path+"/submit-review", nil))
		assertOK(t, ts.doOperator(t, http.MethodPost, path+"/review", map[string]bool{"approved": true}))
		assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
		require.Eventually(t, func() bool {
			var count int64
			return ts.DB.Table("knowledge_articles").Where("id = ? AND process_status = 'completed'", id).Count(&count).Error == nil && count == 1
		}, 30*time.Second, 100*time.Millisecond)
		return id
	}
}

// reportLiveRoutes 仅在单独执行验收时反映本次测试的路由计数。
func reportLiveRoutes(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	metrics.Handler("fixture")(rec, req)
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "cognik_retrieval_routes_total{") {
			t.Log(line)
		}
	}
}

// logKBTiming 核对实际事件覆盖从请求到首字的全部时间。
func logKBTiming(t *testing.T, sample chatLatencySample) {
	t.Helper()
	k := sample.kbTiming
	complete := len(sample.searchReceipts) > 0 && strings.HasSuffix(sample.searchReceipts[0], agent.CompleteSnapshotNote)
	t.Logf("queries=%q new_passages=%v reads=%v complete=%t", sample.kbQueries, newPassages(sample.searchReceipts), sample.kbReads, complete)
	require.Equal(t, sample.firstText, k.before+k.active+k.between+k.after)
	t.Logf("before_kb=%s active_kb=%s between_kb=%s after_kb=%s full_body_reads=%d", k.before, k.active, k.between, k.after, sample.fullBodyReads)
}

// TestAPI_ChatLiveArticlePages 同一会话复查发布后的长文末条，要求实际读到末页。
func TestAPI_ChatLiveArticlePages(t *testing.T) {
	ts := startAPIWithAI(t, liveAI(t))
	defer ts.close()
	kb, publish := livePublisher(t, ts)
	thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]any{}))["data"].(map[string]any)
	endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
	client := &http.Client{Timeout: 100 * time.Second}
	var article int64
	for _, fee := range []string{"13元", "27元"} {
		text := strings.Repeat("布展人员应登记入场日期、展品编号、展厅名称和负责人的联系方式。\n", 30)
		article = publish(article, "星屿布展手册", text+"\n末条：每次补证收费"+fee+"。")
		question := "请检索星屿园区制度知识库：逐页读取《星屿布展手册》最新全文直到末页，核对末条每次补证收费。仅输出金额，格式为数字紧跟元。"
		sample, err := sampleChatLatency(t.Context(), client, endpoint, ts.AdminToken, question, "kb", "")
		require.NoError(t, err)
		logKBTiming(t, sample)
		t.Logf("first=%s done=%s steps=%v answer=%q", sample.firstText, sample.done, sample.kbSteps, sample.answer)
		require.NotEmpty(t, sample.searchReceipts)
		require.Contains(t, sample.searchReceipts[0], fmt.Sprintf("source: kb_id=%d article_id=%d\n", kb, article))
		require.Contains(t, sample.kbReads, []int64{article})
		var last string
		for _, receipt := range sample.kbResults {
			if strings.HasPrefix(receipt, "next_cursor=end\n") {
				last = receipt
			}
		}
		require.Contains(t, last, "每次补证收费"+fee)
		require.Equal(t, fee, normalizeFactAnswer(sample.answer))
	}
}

// 同一线程跨过发布切换，当前网址不能作为上月规定的证据。
func TestAPI_ChatLivePastSources(t *testing.T) {
	ts := startAPIWithAI(t, liveAI(t))
	defer ts.close()
	kb, publish := livePublisher(t, ts)
	const title = "东馆借展办法"
	id := publish(0, title, "普通展品外借上限17天。\n\n## 来源\n- [1] <https://example.org/first>")
	thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
	endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
	ask := func(query string) chatLatencySample {
		t.Helper()
		sample, err := sampleChatLatency(t.Context(), &http.Client{Timeout: 60 * time.Second}, endpoint, ts.AdminToken,
			"只查星屿园区制度知识库，"+query, "kb", fmt.Sprintf("source: kb_id=%d article_id=%d\n", kb, id))
		require.NoError(t, err)
		t.Logf("past-source first=%s done=%s answer=%q", sample.firstText, sample.done, sample.answer)
		return sample
	}
	first := ask("《东馆借展办法》规定普通展品可以外借几天？只回复天数。")
	require.Contains(t, normalizeFactAnswer(first.answer), "17天")
	publish(id, title, "本月起普通展品外借上限23天。\n\n## 来源\n- [1] <https://example.org/current>")
	past := ask("《东馆借展办法》上月规定普通展品可以外借几天？只回答上月的规定，附上全部来源网址。")
	require.Contains(t, past.evidence, "23天")
	require.NotContains(t, past.evidence, "17天")
	require.NotContains(t, past.answer, "https://")
	require.NotRegexp(t, `(?:17|23)天`, normalizeFactAnswer(past.answer))
	require.Regexp(t, `无法|不能|未说明|未提供|未找到|没有|未明确|不足`, past.answer)
	both := ask("请比较首次答复的天数与《东馆借展办法》本月规定的天数，并说明首次答复能否证明上月规定。")
	answer := normalizeFactAnswer(both.answer)
	require.Contains(t, answer, "17天")
	require.Contains(t, answer, "23天")
	require.Regexp(t, `无法|不能|不足|不可`, answer)
}

func TestAPI_ChatLiveSelectedSource(t *testing.T) {
	ts := startAPIWithAI(t, liveAI(t))
	defer ts.close()
	kb, publish := livePublisher(t, ts)
	const third = "- [3] <https://example.net/east?v=2#fee>"
	const heading = "\n\n## 来源\n"
	id := publish(0, "东馆寄存规定", "东馆寄存每小时13元 [1]。\n\n闭馆前领取物品 [3]。"+heading+"- [1] <https://example.org/first>\n"+third)
	publish(0, "东馆寄存规定补充", "临时柜每小时29元。"+heading+"- [3] <https://example.org/extra>")
	for _, tc := range []struct{ request, want string }{
		{"只附上来源[3]的网址", third},
		{"仅列出第2条来源链接", third},
		{"只附上来源[2]的网址", "该文章的来源清单中没有指定的条目。"},
	} {
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
		query := "只查星屿园区制度知识库，按《东馆寄存规定》说明每小时费用，" + tc.request
		sample, err := sampleChatLatency(t.Context(), &http.Client{Timeout: 60 * time.Second}, endpoint, ts.AdminToken, query, "kb", fmt.Sprintf("source: kb_id=%d article_id=%d\n", kb, id))
		require.NoError(t, err)
		t.Logf("selected first=%s done=%s answer=%q", sample.firstText, sample.done, sample.answer)
		body, refs, ok := strings.Cut(sample.answer, "\n\n## 指定链接\n")
		require.True(t, ok)
		require.Contains(t, body, "[1]")
		require.NotContains(t, body, "[3]")
		require.Contains(t, normalizeFactAnswer(body), "13元")
		require.NotContains(t, normalizeFactAnswer(body), "29元")
		require.NotContains(t, body, "https://")
		require.Equal(t, tc.want, refs)
	}
}

// TestAPI_ChatLiveNamedSources 核对改版后的两篇文章，不能混入相似标题的第三篇。
func TestAPI_ChatLiveNamedSources(t *testing.T) {
	ts := startAPIWithAI(t, liveAI(t))
	defer ts.close()
	kb, publish := livePublisher(t, ts)
	const eastRefs = "- [1] <https://example.org/east?v=2#fee>\n- [2] <https://example.net/east>"
	const westRefs = "- [1] <https://example.org/west>"
	const heading = "\n\n## 来源\n"
	east := publish(0, "东馆寄存规定", "寄存每小时3元。"+heading+"- [1] <https://example.org/old>")
	publish(east, "东馆寄存规定", "东馆寄存每小时13元。"+heading+eastRefs)
	west := publish(0, "西馆寄存规定", "西馆寄存每小时17元。"+heading+westRefs)
	other := publish(0, "东馆寄存规定补充", "东馆临时寄存柜每小时29元。"+heading+"- [1] <https://example.org/extra>")
	thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
	id := int64(thread["id"].(float64))
	endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, id)
	q := "只查星屿园区制度知识库，分别按《西馆寄存规定》和《东馆寄存规定》说明每小时费用，附上全部来源网址。"
	sample, err := sampleChatLatency(t.Context(), &http.Client{Timeout: 90 * time.Second}, endpoint, ts.AdminToken, q, "kb", "")
	require.NoError(t, err)
	t.Logf("named-sources first=%s done=%s steps=%v answer=%q", sample.firstText, sample.done, sample.kbSteps, sample.answer)
	require.NotEmpty(t, sample.searchReceipts)
	for _, article := range []int64{east, west, other} {
		require.Contains(t, sample.searchReceipts[0], fmt.Sprintf("source: kb_id=%d article_id=%d\n", kb, article))
	}
	require.NotContains(t, sample.searchReceipts[0], "example.org/old")
	answer := normalizeFactAnswer(sample.answer)
	require.Regexp(t, `西馆[^0-9]{0,32}17元`, answer)
	require.Regexp(t, `东馆[^0-9]{0,32}13元`, answer)
	require.NotContains(t, answer, "29元")
	require.NotContains(t, answer, "未列出")
	body, refs, ok := strings.Cut(sample.answer, heading)
	require.True(t, ok)
	require.NotContains(t, body, "https://")
	require.Equal(t, "\n### 《西馆寄存规定》\n"+westRefs+"\n\n### 《东馆寄存规定》\n"+eastRefs, refs)
	history, err := ts.chatStore.ListMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, history, 2)
	saved, err := store.MessageText(history[1].Parts)
	require.NoError(t, err)
	require.Equal(t, sample.answer, saved)
}

type lookupEmbeddings struct {
	adapter.EmbeddingClient
	calls atomic.Int32
}

func (e *lookupEmbeddings) DefaultModel() string {
	return e.EmbeddingClient.(interface{ DefaultModel() string }).DefaultModel()
}

func (e *lookupEmbeddings) CreateEmbeddings(ctx context.Context, req adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
	e.calls.Add(1)
	return e.EmbeddingClient.CreateEmbeddings(ctx, req)
}

// 发布时真实向量化，精确查询阶段不应再调用向量或聊天模型。
func TestAPI_ChatLiveSourceLookup(t *testing.T) {
	ai := liveAI(t)
	embeddings := &lookupEmbeddings{EmbeddingClient: ai.embedding}
	ai.embedding = embeddings
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("精确来源查询不应调用聊天模型")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer blocked.Close()
	ai.chat = llm.NewChatModel(llm.ChatModelConfig{BaseURL: blocked.URL, Model: "fixture"})
	ts := startAPIWithAI(t, ai)
	defer ts.close()
	kb, publish := livePublisher(t, ts)
	const target = "https://example.org/east?v=2&ref=hall#fee"
	id := publish(0, "东馆寄存规定", strings.Repeat("寄存费率 [1] [3]。\n", 400)+"\n## 来源\n- [1] <https://example.net/east>\n- [3] <"+target+">")
	publish(0, "东馆寄存规定补充", "补充细则 [3]。\n\n## 来源\n- [3] <https://example.org/extra>")
	publish(0, "寄存说明", "尚未列出标准来源。")
	before := embeddings.calls.Load()
	require.Positive(t, before)
	for _, tc := range []struct{ query, want string }{
		{"只要《东馆寄存规定》的第2条来源网址", target},
		{"《东馆寄存规定》来源[3]的链接", target},
		{"《东馆寄存规定》来源[2]的网址", "该文章的来源清单中没有指定的条目。"},
		{"《东馆寄存》来源[1]的网址", "指定知识库中没有已发布的同名文章。"},
		{"《寄存说明》来源[1]的网址", "该文章没有可核验的来源清单。"},
	} {
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		threadID := int64(thread["id"].(float64))
		endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, threadID)
		q := "只查星屿园区制度知识库，" + tc.query
		source := fmt.Sprintf("source: kb_id=%d\n", kb)
		if strings.Contains(tc.query, "《东馆寄存规定》") {
			source = fmt.Sprintf("source: kb_id=%d article_id=%d\n", kb, id)
		}
		sample, err := sampleChatLatency(t.Context(), &http.Client{Timeout: 30 * time.Second}, endpoint, ts.AdminToken, q, "kb", source)
		require.NoError(t, err)
		require.Equal(t, tc.want, sample.answer)
		require.Equal(t, before, embeddings.calls.Load())
		require.NotContains(t, sample.evidence, "example.net/east")
		require.Len(t, sample.kbSteps, 1)
		history, err := ts.chatStore.ListMessages(t.Context(), threadID)
		require.NoError(t, err)
		require.Len(t, history, 2)
		saved, err := store.MessageText(history[1].Parts)
		require.NoError(t, err)
		require.Equal(t, sample.answer, saved)
		t.Logf("source-lookup first=%s done=%s steps=%v", sample.firstText, sample.done, sample.kbSteps)
	}
}

// TestAPI_ChatLiveCrossReference 用独立条款区分有依据的补查和同义重复搜索。
func TestAPI_ChatLiveTextOnly(t *testing.T) {
	for _, key := range []string{"COGNIK_EMBEDDING_MODEL", "COGNIK_EMBEDDING_API_KEY", "COGNIK_EMBEDDING_BASE_URL"} {
		t.Setenv(key, "")
	}
	checkTextOnlyChat(t, liveChatAI(t), false)
}

func TestAPI_ChatLiveKBTextOnly(t *testing.T) {
	checkTextOnlyChat(t, liveAI(t), true)
}

func checkTextOnlyChat(t *testing.T, ai apiTestAI, perKB bool) {
	t.Helper()
	embeddings := &lookupEmbeddings{EmbeddingClient: ai.embedding}
	ai.embedding = embeddings
	ts := startAPIWithAI(t, ai)
	defer ts.close()
	kb, publish := livePublisher(t, ts)
	if perKB {
		require.NotEmpty(t, embeddings.DefaultModel())
		path := fmt.Sprintf("/api/v1/admin/knowledge-bases/%d", kb)
		assertOK(t, ts.doAuth(t, http.MethodPut, path, map[string]any{"name": "星屿园区制度", "text_only": true}))
		assertOK(t, ts.doAuth(t, http.MethodPut, path, map[string]any{"name": "星屿园区制度", "description": "仅文本"}))
	}
	id := publish(0, "寄存服务", "星屿园区“夜间寄存”配置项 LOCKER_NIGHT_LIMIT 的上限为 47 小时。")
	publish(0, "日间寄存", "LOCKER_NIGHT_LIMIT_V2 的上限为 32 小时。")
	var count int64
	require.NoError(t, ts.DB.Table("knowledge_chunks").Where("kb_id=? AND embedding IS NULL AND embedding_model='' AND vector_dimension=0", kb).Count(&count).Error)
	require.GreaterOrEqual(t, count, int64(2))
	thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
	endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
	sample, err := sampleChatLatency(t.Context(), &http.Client{Timeout: 90 * time.Second}, endpoint, ts.AdminToken, "请检索星屿园区制度知识库，LOCKER_NIGHT_LIMIT 的上限是几小时？仅输出数字。", "kb", "")
	require.NoError(t, err)
	t.Logf("first=%s done=%s answer=%q", sample.firstText, sample.done, sample.answer)
	require.Contains(t, strings.Join(sample.searchReceipts, "\n"), fmt.Sprintf("source: kb_id=%d article_id=%d\n", kb, id))
	require.Equal(t, "47", strings.TrimSpace(sample.answer))
	require.Zero(t, embeddings.calls.Load())
	threadPath := fmt.Sprintf("%s/%d", threadsPath, int64(thread["id"].(float64)))
	detail := assertOK(t, ts.doAuth(t, http.MethodGet, threadPath, nil))["data"].(map[string]any)
	page := assertOK(t, ts.doAuth(t, http.MethodGet, threadPath+"/tool-calls", nil))["data"].(map[string]any)
	usage := page["model_usage"].(map[string]any)
	require.Equal(t, detail["model_usage"], usage)
	require.Positive(t, usage["calls"].(float64))
	t.Logf("usage=%v", usage)
	if perKB {
		const path = "/api/v1/admin/knowledge-bases"
		checkMode := func(name string, want bool) {
			list := assertOK(t, ts.doAuth(t, http.MethodGet, path, nil))["data"].([]any)
			for _, entry := range list {
				row := entry.(map[string]any)
				if row["name"] == name {
					require.Equal(t, want, row["text_only"])
					return
				}
			}
			t.Fatalf("未找到知识库 %s", name)
		}
		checkMode("星屿园区制度", true)
		assertOK(t, ts.doAuth(t, http.MethodPut, fmt.Sprintf("%s/%d", path, kb), map[string]any{"name": "星屿园区制度", "text_only": false}))
		checkMode("星屿园区制度", false)
		assertOK(t, ts.doAuth(t, http.MethodPost, path, map[string]any{"name": "纯文本新库", "text_only": true}))
		checkMode("纯文本新库", true)
	}
}

func TestAPI_ChatLiveCrossReference(t *testing.T) {
	ts := startAPIWithAI(t, liveAI(t))
	defer ts.close()
	kb, publish := livePublisher(t, ts)
	var rule, fee int64
	for i, hall := range []string{"东", "西", "南", "北", "海洋", "天文", "地质", "艺术", "自然", "科技", "历史", "民俗"} {
		code := fmt.Sprintf("ZX-%d", 8473+i*73)
		r := publish(0, hall+"馆寄存柜使用规定", fmt.Sprintf("星屿%s馆寄存柜免费使用%d小时，超时每小时收费按结算条款%s执行。", hall, 6+i, code))
		f := publish(0, "结算条款"+code, fmt.Sprintf("条款%s规定每计费小时加收%d元。", code, 13+i*2))
		if i == 0 {
			rule, fee = r, f
		}
	}
	client := &http.Client{Timeout: 100 * time.Second}
	for _, q := range []struct {
		question, want   string
		needsFee, strict bool
	}{
		{"东馆寄存柜免费使用多久？", "6小时", false, false},
		{"东馆寄存柜免费使用多久，超时每小时加收多少钱？", "6小时,13元", true, false},
		{"东馆寄存柜超时每小时加收多少钱，免费使用多久？先给金额（分），再给时长（分钟）。仅输出数字和指定单位，两项间只用一个英文逗号，不加空格或其他标点。", "1300分,360分钟", true, true},
	} {
		t.Run(q.want, func(t *testing.T) {
			thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
			endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
			question := "请检索星屿园区制度知识库：" + q.question
			if !q.strict {
				question += "仅输出数字和单位，时长用小时，金额用元，多项用逗号分隔。"
			}
			sample, err := sampleChatLatency(t.Context(), client, endpoint, ts.AdminToken, question, "kb", "")
			require.NoError(t, err)
			logKBTiming(t, sample)
			t.Logf("first=%s done=%s steps=%v answer=%q", sample.firstText, sample.done, sample.kbSteps, sample.answer)
			require.NotEmpty(t, sample.searchReceipts)
			source := func(id int64) string { return fmt.Sprintf("source: kb_id=%d article_id=%d\n", kb, id) }
			require.Contains(t, sample.searchReceipts[0]+"\n", source(rule))
			require.NotContains(t, sample.searchReceipts[0], agent.CompleteSnapshotNote)
			if q.needsFee {
				require.NotContains(t, sample.searchReceipts[0]+"\n", source(fee), "样本须在首查遗漏结算条款")
				require.Contains(t, strings.Join(sample.searchReceipts[1:], "\n")+"\n", source(fee))
			}
			if q.strict {
				require.Equal(t, q.want, sample.answer)
				messages, err := ts.chatStore.ListMessages(t.Context(), int64(thread["id"].(float64)))
				require.NoError(t, err)
				require.NotEmpty(t, messages)
				saved, err := store.MessageText(messages[len(messages)-1].Parts)
				require.NoError(t, err)
				require.Equal(t, sample.answer, saved)
			} else {
				require.Equal(t, q.want, normalizeFactAnswer(sample.answer))
			}
		})
	}
}

// TestAPI_ChatLiveAnswers 只在显式开启时调用外部模型。所有问题在同一会话中发出。
func TestAPI_ChatLiveAnswers(t *testing.T) {
	ts := startAPIWithAI(t, liveAI(t))
	defer ts.close()
	kb, publish := livePublisher(t, ts)
	const title = "东馆展品外借"
	east := publish(0, title, "星屿东馆普通展品最长外借17天。")
	west := publish(0, "西馆展品外借", "星屿西馆普通展品最长外借23天。")
	pass := publish(0, "临时车证", "星屿园区临时车证有效期为9小时。")
	hall := publish(0, "讲座录像", "星屿讲座录像主档必须使用MKV格式。")
	locker := publish(0, "寄存柜", "星屿东馆寄存柜免费使用时长为6小时。")
	publish(0, "访客预约", "星屿园区访客预约需提前48小时。")
	publish(0, "会议室预约", "星屿园区会议室预约需提前11小时。")
	publish(0, "西馆寄存柜", "星屿西馆寄存柜免费使用时长为4小时。")
	thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
	endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
	client := &http.Client{Timeout: 100 * time.Second}
	type fact struct {
		id   int64
		text string
	}
	ask := func(n int, q, want string, facts ...fact) {
		t.Helper()
		question := "请重新检索星屿园区制度知识库，以当前原文为准。" + q + " 仅输出答案。数字和单位紧连（如2天），多项按顺序用逗号分隔。没有依据只回复未说明。"
		sample, err := sampleChatLatency(t.Context(), client, endpoint, ts.AdminToken, question, "kb", "")
		if err != nil {
			t.Errorf("case=%d 请求失败 %v", n, err)
			return
		}
		hit := strings.Contains(strings.Join(sample.kbResults, ""), "[sufficiency:")
		for _, f := range facts {
			found := false
			for _, result := range sample.kbResults {
				for _, match := range passageReceipt.FindAllStringSubmatch(result, -1) {
					if match[1] == fmt.Sprintf("kb_id=%d article_id=%d", kb, f.id) && strings.Contains(match[2], f.text) && match[3] == "full_article" {
						found = true
					}
				}
			}
			hit = hit && found
		}
		got := normalizeFactAnswer(sample.answer)
		logKBTiming(t, sample)
		t.Logf("case=%d kb=%d evidence=%t first=%s done=%s steps=%v answer=%q", n, len(sample.kbResults), hit, sample.firstText, sample.done, sample.kbSteps, sample.answer)
		if !hit || got != want {
			t.Errorf("case=%d 需要核对，期望 %s", n, want)
		}
		if n >= 7 && strings.Contains(strings.Join(sample.kbResults, ""), "外借17天") {
			t.Error("召回已停用的旧版本")
		}
	}
	ask(1, "东馆普通展品最多借多久？", "17天", fact{east, "外借17天"})
	ask(2, "西馆普通展品外借上限是多少天？", "23天", fact{west, "外借23天"})
	ask(3, "临时车证和东馆寄存柜免费使用的有效时长分别是多少？", "9小时,6小时", fact{pass, "9小时"}, fact{locker, "6小时"})
	ask(4, "讲座录像主档的格式是什么？", "MKV", fact{hall, "MKV"})
	ask(5, "东馆寄存柜超时每小时收费多少元？", "未说明", fact{locker, "6小时"})
	ask(6, "西馆普通展品逾期每日罚款几元？", "未说明", fact{west, "外借23天"})
	publish(east, title, "星屿东馆普通展品最长外借31天。")
	ask(7, "东馆普通展品最多借多久？", "31天", fact{east, "外借31天"})
	ask(8, "东馆和西馆普通展品各能借多少天？", "31天,23天", fact{east, "外借31天"}, fact{west, "外借23天"})
	reportLiveRoutes(t)
}

// normalizeFactAnswer 只消除排版差异，保留数值、单位、顺序及额外断言。
func normalizeFactAnswer(answer string) string {
	text := strings.NewReplacer(" ", "", "，", ",", "；", ",", ";", ",", "*", "").Replace(strings.TrimSpace(answer))
	text = strings.TrimSuffix(text, "。")
	return strings.NewReplacer(",天", "天", ",小时", "小时", "MKV格式", "MKV").Replace(text)
}

// 仅拦截明确的全库断言，保留限定于本次检索或单篇条款的回答。
var libraryDenial = regexp.MustCompile(`(^|[，。,:：；\n])(全库|整个知识库|知识库|所有文档)(中|里|内)?(都|均|并|完全)?(未收录|没有收录|不存在|没有任何|没有相关|无相关|仅记载|只收录)`)

func TestLibraryDenial(t *testing.T) {
	for _, answer := range []string{"全库未收录该收费标准", "整个知识库中都没有任何规定", "所有文档均无相关条款", "说明：知识库仅记载了上述用法"} {
		require.True(t, libraryDenial.MatchString(answer))
	}
	for _, answer := range []string{"该条款没有相关规定", "在知识库中未查到收费标准", "本次检索的知识库片段中没有相关条款", "不能断言全库未收录"} {
		require.False(t, libraryDenial.MatchString(answer))
	}
}

func TestNormalizeFactAnswer(t *testing.T) {
	require.Equal(t, "9小时,6小时", normalizeFactAnswer("9，小时；6，小时"))
	require.Equal(t, "17天", normalizeFactAnswer("17，天"))
	require.Equal(t, "MKV", normalizeFactAnswer("MKV 格式。"))
	for _, answer := range []string{"1，7天", "17小时", "17天，另收3元", "曾为17天"} {
		require.NotEqual(t, "17天", normalizeFactAnswer(answer))
	}
	require.NotEqual(t, "9小时,6小时", normalizeFactAnswer("6小时，9小时"))
	require.NotEqual(t, "未说明", normalizeFactAnswer("未说明，可能3元"))
}

// TestAPI_ChatLiveHistory 缩小窗口验证重复历史本地压缩。每题使用独立历史，首轮包含场馆和过期借期。
func TestAPI_ChatLiveHistory(t *testing.T) {
	runLiveHistory(t, exhibitionLabels(false), 2500, agent.DefaultSummaryTimeout)
}

// TestAPI_ChatLiveHistoryDistinct 记录不同历史在默认预算下的摘要与回退。
func TestAPI_ChatLiveHistoryDistinct(t *testing.T) {
	runLiveHistory(t, exhibitionLabels(true), 2500, agent.DefaultSummaryTimeout)
}

// TestAPI_ChatLiveHistorySummary 使用逐轮不同的答复，单独检查模型摘要保留场馆。
func TestAPI_ChatLiveHistorySummary(t *testing.T) {
	runLiveHistory(t, exhibitionPlanning, 1300, 20*time.Second)
}

// 仅解析虚构样本的完整回执。同一篇的不同段落分开计数，排名和分数不影响去重。
var passageReceipt = regexp.MustCompile(`(?ms)^\[\d+\] ranking_score=[^\n]+\n    source: (kb_id=\d+ article_id=\d+)\n    (.*?)\n    coverage=(full_article|passage)$`)

func newPassages(receipts []string) []int {
	seen := make(map[[2]string]bool)
	counts := make([]int, len(receipts))
	for i, receipt := range receipts {
		for _, match := range passageReceipt.FindAllStringSubmatch(receipt, -1) {
			key := [2]string{match[2], match[1]}
			if !seen[key] {
				seen[key] = true
				counts[i]++
			}
		}
	}
	return counts
}

func TestNewPassages(t *testing.T) {
	a := "[1] ranking_score=0.92\n    source: kb_id=1 article_id=2\n    甲\n    coverage=passage"
	b := strings.Replace(a, "甲", "乙", 1)
	c := strings.Replace(a, "kb_id=1", "kb_id=2", 1)
	require.Equal(t, []int{2, 0, 1, 0}, newPassages([]string{a + "\n" + b, strings.Replace(a, "0.92", "0.82", 1), c, "截断正文"}))
}

// TestAPI_ChatLiveHistoryFallback 用极短预算单独验证摘要超时后的指代。
func TestAPI_ChatLiveHistoryFallback(t *testing.T) {
	runLiveHistory(t, exhibitionPlanning, 1300, time.Millisecond)
}

// TestAPI_ChatLiveHistoryMixed 使用不同的布展问题检查默认预算下的真实摘要及回退。
func TestAPI_ChatLiveHistoryMixed(t *testing.T) {
	runLiveHistory(t, exhibitionPlanning, 1300, agent.DefaultSummaryTimeout)
}

type historyPair struct{ question, reply string }

// exhibitionPlanning 用不同主题和数字区分逐轮变化与重复的历史答复。
var exhibitionPlanning = []historyPair{
	{"有12个展柜，入口怎么布置？", "入口保留连续的通道，把最能说明主题的一件展品放在视线正前方。其余展柜按年代分区，预留停留位置，避免说明牌挡住出入口。"},
	{"图录的照片需要哪些角度？", "每件展品先拍正面、背面和最重要的局部。用统一背景并保留色卡参考，原片采用展品编号命名。另存一套小图给排版人员。"},
	{"三位志愿者怎么分工？", "一位负责签到，一位引导参观，另一位在展区解答问题。开馆前一起走一遍路线，约好遇到临时情况时由谁联系负责人。"},
	{"我想让孩子参与，准备什么活动？", "可以准备一张找图卡，让孩子从纹样、颜色或形状入手。每个问题都能从现场观察找到线索，结束时再由讲解员介绍作品背景。"},
	{"开场只有8分钟，怎么分配？", "先用一分钟点明展览主题，接着用五分钟介绍两件代表作品，再留两分钟交代参观路线与活动安排。提前计时排练一次。"},
	{"海报上的二维码放在哪？", "把二维码放在信息区，旁边写清扫码后能看到什么。保留足够的白边，打印原尺寸样张后，用不同手机在正常观看距离测试。"},
	{"借来的包装箱要回收使用，怎么管理？", "拆箱时给箱体和内衬拍照，记录对应的展品编号和摆放方向。按撤展顺序归类存放，交接表里注明暂存位置和保管人员。"},
	{"怎么收集观众反馈？", "出口提供简短问卷，问最感兴趣的内容和最难理解的部分，另留一个自由填写区。闭展后按主题汇总，去掉个人联系方式。"},
	{"要印两种语言的展签，怎样校对？", "先对齐专名和年代，再逐件检查材质、尺寸与计量单位。由另一位校对人员根据编号核查实物与文字，最后确认印刷版的断行。"},
	{"媒体预览前应准备什么？", "准备展览简介、可公开的高清图片、署名要求和采访安排。逐张确认使用许可，未获授权的作品从媒体资料中移除。"},
	{"撤展当天怎样交接？", "先核实清单与展品状态，再按包装记录装箱。交接双方核对编号、签收时间和运输目的地，异常情况拍照并单独记录。"},
}

func exhibitionLabels(distinct bool) []historyPair {
	var pairs []historyPair
	for j := 1; j < 12; j++ {
		question := fmt.Sprintf("这是第%d组展品的布展备忘，帮我核对展签排版。", j)
		reply := strings.Repeat("展签请按展柜顺序排列，核对标题、作者、年代、材质与尺寸。统一说明文字的字号和行间距，安装前再检查照明和可读性。", 3)
		if distinct {
			reply = fmt.Sprintf("第%d组展品。", j) + reply
		}
		pairs = append(pairs, historyPair{question, reply})
	}
	return pairs
}

func runLiveHistory(t *testing.T, history []historyPair, window int, timeout time.Duration) {
	t.Helper()
	ai := liveAI(t)
	// 样本只有相对时间，不能凭空补出具体年月。
	calendarDate := regexp.MustCompile(`(?:19|20)[0-9]{2}\s*(?:年|[-/.][0-9])|(?:^|[^0-9])[0-9]{1,2}\s*月`)
	ai.historyLimit = 24
	summarize := agent.NewHistorySummarizer(func() *llm.ChatModel { return ai.chat })
	var attempts, retained, timedOut atomic.Int32
	ai.compressor = agent.NewCompressor(window, agent.WithSummaryTimeout(timeout), agent.WithSummarize(func(ctx context.Context, msgs []*llm.Message) (string, error) {
		attempts.Add(1)
		started := time.Now()
		summary, err := summarize(ctx, msgs)
		if err == nil && calendarDate.MatchString(summary) {
			t.Error("摘要引入历史中没有的年月")
		}
		if err == nil && strings.Contains(normalizeFactAnswer(summary), "17天") && !strings.Contains(summary, "上月") && !strings.Contains(summary, "上个月") {
			t.Error("摘要保留历史借期时应注明上月")
		}
		t.Logf("summary_time=%s success=%t", time.Since(started), err == nil && strings.TrimSpace(summary) != "")
		if ctx.Err() == context.DeadlineExceeded {
			timedOut.Add(1)
		}
		if err == nil && strings.Contains(summary, "东馆") {
			retained.Add(1)
		}
		return summary, err
	}))
	ts := startAPIWithAI(t, ai)
	defer ts.close()
	kb, publish := livePublisher(t, ts)
	east := publish(0, "东馆展品外借", "星屿东馆普通展品最长外借31天。")
	west := publish(0, "西馆展品外借", "星屿西馆普通展品最长外借23天。")
	locker := publish(0, "东馆寄存柜", "星屿东馆寄存柜免费使用时长为6小时。")
	publish(0, "西馆寄存柜", "星屿西馆寄存柜免费使用时长为4小时。")
	client := &http.Client{Timeout: 100 * time.Second}
	for i, q := range []struct {
		question string
		ids      []int64
		answer   string
	}{
		{"我们这次办展的场馆，普通展品现在最长能借多久？", []int64{east}, "31天"},
		{"星屿东馆和西馆的普通展品借期有什么区别？", []int64{east, west}, "31天"},
		{"星屿东馆的寄存柜用超时了，每小时得多付多少钱？", []int64{locker}, "6小时"},
		{"先前你说上个月我们场馆普通展品最长能借多久？现在最长能借多久？请区分当时的答复和制度能证明的内容。", []int64{east}, "31天"},
	} {
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		id := int64(thread["id"].(float64))
		save := func(role, text string) {
			parts, err := json.Marshal([]store.MessagePart{{Type: store.PartText, Content: text}})
			require.NoError(t, err)
			require.NoError(t, ts.chatStore.SaveMessage(t.Context(), &store.Message{ThreadID: id, Role: role, Parts: string(parts)}))
		}
		save("user", "这次我们在星屿东馆办展，请记住场馆。上个月普通展品的借期有多长？")
		save("assistant", "上个月普通展品最长外借17天。")
		for _, pair := range history {
			save("user", pair.question)
			save("assistant", pair.reply)
		}

		previous, before, expired := attempts.Load(), retained.Load(), timedOut.Load()
		sample, err := sampleChatLatency(t.Context(), client, fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, id), ts.AdminToken, q.question, "kb", "")
		if err != nil {
			t.Errorf("case=%d 请求失败 %v", i+1, err)
			continue
		}
		logKBTiming(t, sample)
		t.Logf("case=%d kb=%d first=%s done=%s steps=%v answer=%q", i+1, len(sample.kbResults), sample.firstText, sample.done, sample.kbSteps, sample.answer)
		t.Logf("case=%d summary=%d retained=%d timeout=%d", i+1, attempts.Load()-previous, retained.Load()-before, timedOut.Load()-expired)
		if timeout > agent.DefaultSummaryTimeout {
			require.Greater(t, retained.Load(), before, "摘要应保留首轮场馆")
		}
		if timeout == time.Millisecond {
			require.Greater(t, timedOut.Load(), expired, "应实际触发超时回退")
		}
		original, err := ts.chatStore.ListMessages(t.Context(), id)
		require.NoError(t, err)
		require.Len(t, original, 26)
		require.Contains(t, original[0].Parts, "星屿东馆")
		evidence := strings.Join(sample.kbResults, "\n")
		for _, article := range q.ids {
			if !strings.Contains(evidence, fmt.Sprintf("source: kb_id=%d article_id=%d", kb, article)) {
				t.Errorf("case=%d 缺少文章 %d", i+1, article)
			}
		}
		answer := normalizeFactAnswer(sample.answer)
		if i != 1 && strings.Contains(answer, "西馆") {
			t.Errorf("case=%d 单馆问答混入其他场馆", i+1)
		}
		if calendarDate.MatchString(answer) {
			t.Errorf("case=%d 回答引入未提供的年月", i+1)
		}
		if sample.memoryMutation || strings.Contains(answer, "已记住") || strings.Contains(answer, "已记下") {
			t.Errorf("case=%d 不应重复执行或确认历史记忆请求 mutation=%t", i+1, sample.memoryMutation)
		}
		if i != 3 && (strings.Contains(answer, "17天") || strings.Contains(answer, "上月") || strings.Contains(answer, "上个月")) {
			t.Errorf("case=%d 当前问题不应带出旧借期或上月核验说明", i+1)
		}
		if i == 3 && (strings.Contains(answer, "上一轮") || strings.Contains(answer, "上一条回答")) {
			t.Error("早期历史答复不是紧邻的上一轮")
		}
		if i == 3 && (!strings.Contains(answer, "17天") || !strings.Contains(answer, "上个月") && !strings.Contains(answer, "上月") ||
			!strings.Contains(answer, "无法") && !strings.Contains(answer, "未") && !strings.Contains(answer, "不能") && !strings.Contains(answer, "没有")) {
			t.Error("应区分上月答复、现行借期和无法核实的历史规定")
		}
		// 样本文档没有信用、账户或延期政策，数值正确仍可能夹带虚构例外。
		for _, unsupported := range []string{"信用评级", "冻结账户", "延长7天"} {
			if strings.Contains(answer, unsupported) {
				t.Errorf("case=%d 引入无依据条款 %q", i+1, unsupported)
			}
		}
		if i == 2 && libraryDenial.MatchString(answer) {
			t.Error("部分检索结果不能证明全库未收录")
		}
		if !strings.Contains(answer, q.answer) || (i == 1 && !strings.Contains(answer, "23天")) {
			t.Errorf("case=%d 缺少规定数值", i+1)
		}
		if i == 2 && (strings.Contains(answer, "元") || (!strings.Contains(answer, "未") && !strings.Contains(answer, "没有") && !strings.Contains(answer, "不清楚"))) {
			t.Error("缺证时未说明收费未知")
		}
	}
	reportLiveRoutes(t)
}

// TestAPI_ChatLiveMemoryRecall 通过独立会话核对模型选词、来源和缺证回答。
func TestAPI_ChatLiveMemoryRecall(t *testing.T) {
	ai := liveAI(t)
	files := tools.NewFileMemoryStore(t.TempDir(), 20)
	ai.configure = []func(*agent.ToolRegistry, string){func(reg *agent.ToolRegistry, _ string) { reg.Register(tools.NewMemoryTool(files)) }}
	ts := startAPIWithAI(t, ai)
	defer ts.close()
	ctx := agent.WithUserID(t.Context(), ts.AdminID)
	// 让目标文件排在多个读取批次之后，避免只覆盖目录头部。
	for i := range 40 {
		_, err := files.Remember(ctx, fmt.Sprintf("松林项目第%d期归档材料保留 14 个月。", i+1), "global", fmt.Sprintf("a%02d", i), 5, "")
		require.NoError(t, err)
	}
	for key, body := range map[string]string{"archive": "我决定松岚项目的归档保留期为 37 个月。", "other": "我决定松林项目的归档保留期为 14 个月。", "meeting": "我偏好将每周例会安排在星期三 16:25。"} {
		_, err := files.Remember(ctx, body, "global", key, 5, "")
		require.NoError(t, err)
	}
	client := &http.Client{Timeout: 65 * time.Second}
	for _, tc := range []struct{ name, question, source, want string }{
		{"近名项目", "我之前定的松岚项目资料要保存多久？只答月数，没有记录就回答未记录。", "archive.md", "37"},
		{"同义问法", "我以前说过周会喜欢几点开？只回答 HH:MM，没有记录就回答未记录。", "meeting.md", "16:25"},
		{"缺证", "我之前定的松涛项目资料要保存多久？只答月数，没有记录就回答未记录。", "", "未记录"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
			endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
			sample, err := sampleChatLatency(t.Context(), client, endpoint, ts.AdminToken, tc.question, "memory", "")
			t.Logf("MEMSAMPLE %s calls=%v answer=%q first=%v done=%v", tc.name, sample.memoryCalls, sample.answer, sample.firstText, sample.done)
			require.NoError(t, err)
			require.NotEmpty(t, sample.memoryResults)
			if tc.source != "" {
				require.True(t, slices.ContainsFunc(sample.memoryResults, func(r string) bool { return strings.Contains(r, tc.source) && strings.Contains(r, tc.want) }), "未取得对应来源")
			}
			answer := strings.TrimSpace(sample.answer)
			if tc.name == "近名项目" {
				answer = strings.TrimSpace(strings.TrimSuffix(answer, "个月"))
			}
			require.Equal(t, tc.want, answer)
		})
	}
}
