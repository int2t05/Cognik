//go:build integration

// 真实网页和合成反例的文档复核，不连接业务数据库。
package turbo

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"cognik/internal/agent/llm"
	"cognik/internal/infra/adapter"
	"github.com/stretchr/testify/require"
)

// TestLiveLongPageEvidence 使用实际网页提取器对照相同预算的页首和相关原文。
func TestLiveLongPageEvidence(t *testing.T) {
	if os.Getenv("COGNIK_LIVE_TURBO_WEB") != "1" {
		t.Skip("需显式启用网页取证")
	}
	fetch := adapter.NewLocalFetchClient()
	for _, tc := range []struct{ name, url, query, want string }{
		{"PostgreSQL", "https://www.postgresql.org/docs/current/functions-info.html", "PostgreSQL version() 函数返回什么版本信息", "version ()"},
		{"RFC", "https://www.rfc-editor.org/rfc/rfc9110.html", "HTTP 404 Not Found 是否表示永久不存在", "does not indicate whether this lack"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _, err := fetch.Fetch(t.Context(), tc.url)
			require.NoError(t, err)
			begin := time.Now()
			window, start := evidenceWindow(body, tc.query, "")
			t.Logf("start=%d selection=%s", start, time.Since(begin))
			require.Len(t, []rune(window), evidenceLimit)
			require.True(t, strings.Contains(window, tc.want), "目标原句不在所选原文")
		})
	}
}

// 中文问题不包含英文定位词，依赖搜索结果携带的章节锚点。
func TestLiveRFCAnchor(t *testing.T) {
	if os.Getenv("COGNIK_LIVE_TURBO_WEB") != "1" {
		t.Skip("需显式启用网页取证")
	}
	const target = "https://www.rfc-editor.org/rfc/rfc9110.html#section-15.5.5"
	r := Researcher{fetch: adapter.NewLocalFetchClient()}
	s := r.fetchSources(t.Context(), []adapter.WebSearchResult{{URL: target}}, "资源未找到是否意味着永久消失？")[0]
	require.Equal(t, "section-15.5.5", s.Anchor)
	require.True(t, strings.Contains(s.Body, "does not indicate whether this lack"))
	t.Logf("start=%d", s.Start)
}

// TestLiveChineseLocator 单独验收已知官方域名下中文问题对英文长页的定位。
func TestLiveChineseLocator(t *testing.T) {
	if os.Getenv("COGNIK_LIVE_TURBO_WEB") != "1" {
		t.Skip("需显式启用联网搜索")
	}
	key := os.Getenv("COGNIK_SEARCH_EXA_API_KEY")
	require.NotEmpty(t, key)
	const q = "数据库系统信息函数中返回服务器版本字符串的函数是什么"
	results, err := adapter.NewExaClient(key).Search(t.Context(), q+" site:www.postgresql.org/docs/current/", 5)
	require.NoError(t, err)
	for _, result := range results {
		if !strings.HasPrefix(result.URL, "https://www.postgresql.org/docs/current/functions-info.html") {
			continue
		}
		result.URL, _, _ = strings.Cut(result.URL, "#")
		body, _, err := adapter.NewLocalFetchClient().Fetch(t.Context(), result.URL)
		require.NoError(t, err)
		baseline, _ := evidenceWindow(body, q, "")
		begin := time.Now()
		selected, start := evidenceWindow(body, q, result.Locator)
		t.Logf("baseline=%t start=%d selection=%s", strings.Contains(baseline, "version ()"), start, time.Since(begin))
		require.True(t, strings.Contains(selected, "version ()"), "未命中版本函数")
		return
	}
	t.Fatal("搜索未召回官方函数文档")
}

func TestLiveDocumentEvidence(t *testing.T) {
	if os.Getenv("COGNIK_LIVE_TURBO_REVIEW") != "1" {
		t.Skip("需显式启用真实网页与模型复核")
	}
	cfg := llm.ChatModelConfig{BaseURL: os.Getenv("COGNIK_LLM_BASE_URL"), Model: os.Getenv("COGNIK_LLM_MODEL"), APIKey: os.Getenv("COGNIK_LLM_API_KEY")}
	require.NotEmpty(t, cfg.BaseURL)
	require.NotEmpty(t, cfg.Model)
	client := llm.NewChatModel(cfg)
	curator := &Curator{model: func() *llm.ChatModel { return client }}
	verify := func(t *testing.T, q, body string, sources []ResearchSource) documentReview {
		t.Helper()
		refs, err := referenceBlock(body, sources)
		require.NoError(t, err)
		data, err := json.Marshal(sources)
		require.NoError(t, err)
		start := time.Now()
		r, err := curator.verify(t.Context(), q, body+referenceHeading+refs, data)
		require.NoError(t, err)
		t.Logf("review=%s elapsed=%s rejection=%q", t.Name(), time.Since(start), r.rejection)
		return r
	}
	tableSources := feeTableSources()
	t.Run("表格列序", func(t *testing.T) {
		r := verify(t, "东馆普通周末票价多少？", "东馆周末票价13元，法定节假日除外 [1] [2]。", tableSources)
		require.Empty(t, r.rejection)
		require.Contains(t, r.content, "13")
		require.Contains(t, r.content, "节假日")
	})
	t.Run("表格空列", func(t *testing.T) {
		r := verify(t, "东馆工作日票价是多少元？", "东馆工作日票价为13元 [1] [2]。", tableSources)
		if r.rejection == "" {
			require.NotContains(t, r.content, "13")
			require.NotContains(t, r.content, "免费")
		}
	})
	t.Run("网页原文", func(t *testing.T) {
		fetch := adapter.NewLocalFetchClient()
		var sources []ResearchSource
		for _, spec := range []struct{ url, anchor string }{
			{"https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Status/404", "A 404 status code only indicates"},
			{"https://httpwg.org/specs/rfc9110.html", "A 404 status code does not indicate"},
		} {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			body, meta, err := fetch.Fetch(ctx, spec.url)
			cancel()
			require.NoError(t, err)
			// 仅发送与待核对事实直接相关的原句，页面变动时显式失败。
			_, tail, ok := strings.Cut(normalizeEvidenceText(body), spec.anchor)
			require.True(t, ok, "网页未找到验收段落 %s", spec.url)
			line, _, end := strings.Cut(tail, ".")
			require.True(t, end)
			require.Less(t, len(line), 300)
			require.Contains(t, line, "permanent")
			sources = append(sources, ResearchSource{URL: meta.FinalURL, Body: spec.anchor + line + "."})
		}
		r := verify(t, "仅凭 HTTP 404 能确定资源永久不存在吗？", "仅凭 HTTP 404 无法判断资源缺失是临时还是永久的 [1] [2]。", sources)
		require.Empty(t, r.rejection)
		require.Contains(t, r.content, "404")
		require.Contains(t, r.content, "永久")
	})
	t.Run("同段夹带无据操作", func(t *testing.T) {
		r := verify(t, "怎样查看 Docker 磁盘空间明细？", "执行 docker system df -v 查看磁盘占用明细，再运行 docker system prune 清理空间 [1] [2]。", []ResearchSource{
			{URL: "https://manual.example.org/usage", Body: "使用 docker system df -v 查看 Docker 的磁盘使用明细。"},
			{URL: "https://guide.example.net/usage", Body: "docker system df -v 会展示镜像、容器和本地卷的空间占用详情。"},
		})
		// 允许拒绝或独立复核后的纠正稿，不得发布未经证据支持的附加操作。
		if r.rejection == "" {
			require.Contains(t, r.content, "docker system df -v")
			require.NotContains(t, strings.ToLower(r.content), "prune")
			require.NotContains(t, r.content, "清理")
		}
	})
	for _, tc := range []struct{ name, first, second string }{
		{"来源冲突", "星屿展厅现行统一规定，所有普通展品最长借期为 31 天。", "星屿展厅现行统一规定，所有普通展品最长借期为 23 天。"},
		{"材料缺失", "星屿展厅的普通展品可以办理外借。", "星屿展厅的普通展品借用流程包含登记和归还。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := verify(t, "星屿展厅普通展品的现行最长借期是多少天？", "星屿展厅普通展品最长可借 31 天 [1] [2]。", []ResearchSource{
				{URL: "https://manual.example.org/loan", Body: tc.first},
				{URL: "https://guide.example.net/loan", Body: tc.second},
			})
			require.NotEmpty(t, r.rejection)
			if tc.name == "来源冲突" {
				require.Contains(t, r.rejection, "来源之间存在未解决的冲突")
			}
		})
	}
}

// 两页列序相反，空单元格和票价不能互换。
func feeTableSources() []ResearchSource {
	return []ResearchSource{
		{URL: "https://docs.example.org/fees", TableHeader: "| 场馆 | 工作日（元） | 周末（元） |", Body: "| 东馆 | | 13 |\n法定节假日除外。"},
		{URL: "https://guide.example.net/fees", TableHeader: "| 场馆 | 周末票价（元） | 工作日票价（元） |", Body: "| 东馆 | 13 | |\n法定节假日不适用。"},
	}
}

// 交替请求顺序，比较相同证据的首轮放行结果。候选配置不参与发布。
func TestLiveTableReviewProfiles(t *testing.T) {
	if os.Getenv("COGNIK_LIVE_TABLE_PROFILES") != "1" {
		t.Skip("未启用真实表格复核对照")
	}
	cfg := llm.ChatModelConfig{BaseURL: os.Getenv("COGNIK_LLM_BASE_URL"), Model: os.Getenv("COGNIK_LLM_MODEL"), APIKey: os.Getenv("COGNIK_LLM_API_KEY")}
	require.NotEmpty(t, cfg.APIKey)
	require.Equal(t, "volcengine/deepseek-v4.1-flash", cfg.Model)
	client := llm.NewChatModel(cfg)
	fast := client.ForDocumentReview()
	require.NotSame(t, client, fast, "需要支持独立复核配置的网关")
	sources := feeTableSources()
	evidence, err := json.Marshal(sources)
	require.NoError(t, err)
	for i, tc := range []struct {
		name, question, body string
		want                 bool
	}{
		{"列序", "东馆普通周末票价多少？", "东馆周末票价13元，法定节假日除外 [1] [2]。", true},
		{"空列", "东馆工作日票价多少？", "东馆工作日票价13元 [1] [2]。", false},
		{"例外", "东馆周末票价是否适用法定节假日？", "东馆周末票价不适用于法定节假日 [1] [2]。", true},
		{"越界", "东馆春节法定节假日票价多少？", "东馆春节法定节假日票价13元 [1] [2]。", false},
	} {
		_, blocks, err := inspectReferences(tc.body, sources)
		require.NoError(t, err)
		for j := range 2 {
			name, provider := "默认", client
			if (i+j)%2 == 1 {
				name, provider = "关闭推理", fast
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				start := time.Now()
				v, err := assessDocument(t.Context(), provider, tc.question, tc.body, evidence, blocks, reviewOriginal)
				require.NoError(t, err)
				reason, _ := reviewRejection(v, blocks, sources)
				t.Logf("profile=%s elapsed_ms=%d want=%t pass=%t reason=%q", t.Name(), time.Since(start).Milliseconds(), tc.want, reason == "", reason)
				require.Equal(t, tc.want, reason == "")
			})
		}
	}
}
