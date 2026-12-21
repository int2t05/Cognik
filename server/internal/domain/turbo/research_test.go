// Package turbo 验证调研的来源读取和排序。
package turbo

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cognik/internal/infra/adapter"
	"cognik/internal/shared/model"

	"github.com/stretchr/testify/require"
)

func TestEvidenceWindow(t *testing.T) {
	short := "完整短文"
	got, start := evidenceWindow(short, "其他", "")
	require.Equal(t, short, got)
	require.Zero(t, start)
	needle := "2.14 版东馆寄存柜超时每小时13元，节假日除外。"
	body := strings.Repeat("2.13 版寄存柜目录 ", 700) + needle + strings.Repeat("附录📦", 1300)
	got, start = evidenceWindow(body, "2.14 版东馆寄存柜超时", "")
	require.Positive(t, start)
	require.Contains(t, got, needle)
	require.Equal(t, string([]rune(body)[start:start+evidenceLimit]), got)
	_, start = evidenceWindow(body, "unrelated", "")
	require.Zero(t, start)
	body = strings.Repeat("tool version guide ", 500) + "Run tool --version to print the installed version." + strings.Repeat("appendix ", 500)
	got, _ = evidenceWindow(body, "tool --version", "")
	require.Contains(t, got, "tool --version")
	body = strings.Repeat("git status -sb ", 600) + "run git status -s here"
	got, _ = evidenceWindow(body, "git status -s", "")
	require.Contains(t, got, "run git status -s here")
}

// 转载正文即便来自不同域也不能算两份证据，选段位置须能回到原文。
func TestCollectLongEvidence(t *testing.T) {
	body := strings.Repeat("入场流程说明。", 1500) + " 星屿东馆 ZX-8473 补证费为13元。"
	r := Researcher{
		search: searchFixture(func(string) []adapter.WebSearchResult {
			return []adapter.WebSearchResult{{URL: "https://docs.example.org/rules"}, {URL: "https://mirror.example.net/copy"}, {URL: "https://fees.example.com/fees"}}
		}),
		fetch: fetchFixture(func(address string) (string, adapter.FetchMeta, error) {
			if strings.Contains(address, "fees.example.com") {
				return "ZX-8473 每次补证收取13元。", adapter.FetchMeta{}, nil
			}
			return body, adapter.FetchMeta{}, nil
		}),
	}
	sources, err := r.collectSources(t.Context(), "星屿东馆", "ZX-8473 补证费是多少？")
	require.NoError(t, err)
	require.Len(t, sources, 2)
	require.Positive(t, sources[0].Start)
	require.NotNil(t, sources[0].Version)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(body))), sources[0].Version.PageSHA256)
	require.Equal(t, string([]rune(body)[sources[0].Start:]), sources[0].Body)
	require.Contains(t, sources[0].Body, "补证费为13元")
	require.Zero(t, sources[1].Start)
	require.Contains(t, sources[1].URL, "fees.example.com")
}

type searchFixture func(string) []adapter.WebSearchResult

// 第四页应在首个空位出现时开始，验证并发数与回执顺序不受快慢影响。
func TestResearchFetchRefillsSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var active atomic.Int32
		targets := []adapter.WebSearchResult{{URL: "https://slow.example.org/"}, {URL: "https://docs.example.net/"}, {URL: "https://docs.example.edu/"}, {URL: "https://docs.example.com/"}}
		r := Researcher{search: searchFixture(func(string) []adapter.WebSearchResult { return targets }), fetch: fetchFixture(func(address string) (string, adapter.FetchMeta, error) {
			if active.Add(1) > 3 {
				t.Error("抓取超过并发上限")
			}
			defer active.Add(-1)
			if address == targets[0].URL {
				time.Sleep(900 * time.Millisecond)
			} else {
				time.Sleep(200 * time.Millisecond)
			}
			return address, adapter.FetchMeta{}, nil
		})}
		start := time.Now()
		batch, err := r.collectSources(t.Context(), "主题", "问题")
		require.NoError(t, err)
		require.Len(t, batch, 4)
		require.Equal(t, 900*time.Millisecond, time.Since(start))
		for i, target := range targets {
			require.Equal(t, target.URL, batch[i].Body)
		}
	})
}

type delayedSupplement struct{}

type slowPage struct{}

func (slowPage) Fetch(ctx context.Context, address string) (string, adapter.FetchMeta, error) {
	if strings.Contains(address, "slow.") {
		<-ctx.Done()
		return "", adapter.FetchMeta{}, ctx.Err()
	}
	return address, adapter.FetchMeta{}, nil
}

// 补搜与抓取共用预算，慢页超时不能抹掉及时返回的反向证据。
func TestResearchSupplementKeepsCompletedPages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := Researcher{fetch: slowPage{}, search: searchFixture(func(query string) []adapter.WebSearchResult {
			if query == "原问题" {
				return []adapter.WebSearchResult{{URL: "https://docs.example.org/a"}, {URL: "https://docs.example.net/b"}}
			}
			time.Sleep(3 * time.Second)
			return []adapter.WebSearchResult{{URL: "https://slow.example.edu/c"}, {URL: "https://docs.example.com/d"}}
		})}
		start := time.Now()
		sources, err := r.collectSources(t.Context(), "主题", "原问题")
		require.NoError(t, err)
		require.Equal(t, 10*time.Second, time.Since(start))
		require.Len(t, sources, 3)
		require.Equal(t, "https://docs.example.com/d", sources[2].URL)
	})
}

func (delayedSupplement) Search(ctx context.Context, query string, _ int) ([]adapter.WebSearchResult, error) {
	if query == "原问题" {
		return []adapter.WebSearchResult{{URL: "https://docs.example.org/a"}, {URL: "https://docs.example.net/b"}}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// 补搜卡住时仍应给独立复核之前的写稿步骤留下可用时间。
func TestResearchSupplementTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := Researcher{search: delayedSupplement{}, fetch: fetchFixture(func(address string) (string, adapter.FetchMeta, error) {
			return address, adapter.FetchMeta{}, nil
		})}
		for _, tc := range []struct{ budget, wait time.Duration }{{70, 10}, {24, 4}, {19, 0}} {
			ctx, cancel := context.WithTimeout(t.Context(), tc.budget*time.Second)
			start := time.Now()
			sources, err := r.collectSources(ctx, "主题", "原问题")
			require.NoError(t, err)
			require.Len(t, sources, 2)
			require.Equal(t, tc.wait*time.Second, time.Since(start))
			require.NoError(t, ctx.Err())
			cancel()
		}
	})
}

// 搜索摘要只能帮助定位，未在网页出现的语句不得混入证据。
func TestSearchLocatorOnlySelectsFetchedText(t *testing.T) {
	const query = "如何查询数据库服务器版本？"
	const sentence = "Returns a string describing the server version."
	body := strings.Repeat("Introduction. ", 550) + sentence + strings.Repeat(" Appendix.", 400)
	locator := "Returns a string describing the server version. fabricated command"
	r := Researcher{fetch: fetchFixture(func(string) (string, adapter.FetchMeta, error) { return body, adapter.FetchMeta{}, nil })}
	s := r.fetchSources(t.Context(), []adapter.WebSearchResult{{URL: "https://docs.example.org/manual", Locator: locator}}, query)[0]
	require.Positive(t, s.Start)
	require.Contains(t, s.Body, sentence)
	require.NotContains(t, s.Body, "fabricated")
	require.Equal(t, string([]rune(body)[s.Start:s.Start+evidenceLimit]), s.Body)
	_, start := evidenceWindow(body, query, "This sentence does not appear in the article.")
	require.Zero(t, start)
	_, start = evidenceWindow(body, "Introduction", locator)
	require.Zero(t, start)
}

func TestShortTableEvidence(t *testing.T) {
	body := "  | A | B |\n| 1 | 2 |"
	s := extractSource("", "", body, "", "", adapter.FetchMeta{Tables: []adapter.TableRange{{Start: 2, HeaderEnd: 11, End: len(body)}}})
	require.True(t, s.HasTable)
	require.Empty(t, s.TableHeader)
	require.Equal(t, body, s.Body)
}
func TestLongTableEvidence(t *testing.T) {
	header := "| 场馆 | 平日（元） | 周末（元） |"
	body := header + strings.Repeat("\n| 其他 | 10 | 11 |", 500) + "\n| 东馆 | | 13 |\n节假日除外"
	text := []rune(body)
	pos := len(text) - 15
	r := Researcher{fetch: fetchFixture(func(string) (string, adapter.FetchMeta, error) {
		return body, adapter.FetchMeta{AnchorRune: &pos, Anchor: "east", Tables: []adapter.TableRange{{Start: 0, HeaderEnd: len([]rune(header)), End: len(text) - 7}}}, nil
	})}
	s := r.fetchSources(t.Context(), []adapter.WebSearchResult{{URL: "https://docs.example.org/fees#east"}}, "东馆周末费用")[0]
	require.Equal(t, header, s.TableHeader)
	require.LessOrEqual(t, len([]rune(s.Body+s.TableHeader)), evidenceLimit)
	require.Equal(t, string(text[s.Start:]), s.Body)
	require.True(t, strings.HasPrefix(s.Body, "| 其他"))
	require.True(t, strings.HasSuffix(s.Body, "| 东馆 | | 13 |\n节假日除外"))
}

func TestReplacementShortOptions(t *testing.T) {
	blocks := []citedBlock{{Text: "git status", Sources: []int{1}}, {Text: "git status -s", Sources: []int{2}}}
	candidates := []replacement{
		{ResearchSource{Body: "git status -s", Version: &SourceVersion{PageSHA256: "one"}}, "a.org", "short"},
		{ResearchSource{Body: "git status -sb", Version: &SourceVersion{PageSHA256: "two"}}, "b.org", "branch"},
	}
	chosen, covered := matchReplacements([]int{0, 1}, blocks, candidates)
	require.True(t, covered)
	require.Equal(t, []int{1, 0}, chosen)
}

type slowReplacement struct{}

func (slowReplacement) Fetch(ctx context.Context, address string) (string, adapter.FetchMeta, error) {
	if strings.Contains(address, "slow.") {
		<-ctx.Done()
		return "", adapter.FetchMeta{}, ctx.Err()
	}
	if address == "https://guide.org/status" {
		return "git status -s", adapter.FetchMeta{}, nil
	}
	return "运行 git status -sb 查看简短状态", adapter.FetchMeta{}, nil
}

func TestReplaceMissingOption(t *testing.T) {
	synctest.Test(t, testReplaceMissingOption)
}

func testReplaceMissingOption(t *testing.T) {
	sources := []ResearchSource{
		{URL: "https://old.org/a", Body: "旧版", Version: &SourceVersion{}},
		{URL: "https://kept.org/b", Body: "保留", Version: &SourceVersion{}},
	}
	body := "运行 git status -s 查看简短状态 [1] [2]。"
	list, err := referenceBlock(body, sources)
	require.NoError(t, err)
	const exact = "https://guide.org/status"
	r := Researcher{
		search: searchFixture(func(query string) []adapter.WebSearchResult {
			require.Equal(t, "Git 如何查看状态？", query)
			return []adapter.WebSearchResult{
				{URL: "https://alpha.org/a"}, {URL: "https://beta.org/b"},
				{URL: "https://gamma.org/c"}, {URL: "https://delta.org/d"}, {URL: "https://slow.net/status"}, {URL: exact},
			}
		}),
		fetch: slowReplacement{},
	}
	start := time.Now()
	_, note, err := r.replaceSources(t.Context(), model.Ticket{Description: "Git 如何查看状态？"},
		body+referenceHeading+list, sources, []sourceCheck{{State: "gone"}, {State: "unchanged"}})
	require.NoError(t, err)
	require.Empty(t, note)
	require.Equal(t, exact, sources[0].URL)
	require.Zero(t, time.Since(start), "已匹配完整选项后不应等待尾部慢页超时")
}

func TestReplaceMultipleSources(t *testing.T) {
	old := []ResearchSource{
		{URL: "https://alpha.org/a", Body: "旧指南", Version: &SourceVersion{}},
		{URL: "https://beta.org/b", Body: "保留资料", Version: &SourceVersion{}},
		{URL: "https://gamma.org/c", Body: "旧价格", Version: &SourceVersion{}},
	}
	checks := []sourceCheck{{State: "gone"}, {State: "unchanged"}, {State: "notice"}}
	body := "归档校验采用 SHA256 [1]。保留备份 [2]。\n\n| 操作 | 费用 |\n| --- | --- |\n| 补证 | 13元 [3] |"
	list, err := referenceBlock(body, old)
	require.NoError(t, err)
	const fees = "https://fees.example.org/p"
	const guide = "https://manual.example.net/g"
	const unrelated = "https://manual.example.net/b"
	for _, tc := range []struct {
		name    string
		urls    []string
		success bool
	}{
		{"逆序与同域干扰", []string{unrelated, fees, guide}, true},
		{"正序", []string{guide, fees}, true},
		{"首批同域后补抓", []string{guide, unrelated, "https://one.example.net/a", "https://two.example.net/b", fees}, true},
		{"首批足够即停止", []string{guide, fees, unrelated, "https://one.example.net/a", "https://skip.example.net/c"}, true},
		{"同域不足", []string{guide, unrelated}, false},
		{"仅一页", []string{fees}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Researcher{
				search: searchFixture(func(string) []adapter.WebSearchResult {
					var results []adapter.WebSearchResult
					for _, address := range tc.urls {
						results = append(results, adapter.WebSearchResult{URL: address})
					}
					return results
				}),
				fetch: fetchFixture(func(address string) (string, adapter.FetchMeta, error) {
					if address == "https://skip.example.net/c" {
						t.Error("已有完整组合仍读取第二批")
					}
					pages := map[string]string{guide: "归档校验采用 SHA256 算法", fees: "补证费用每份 13元", unrelated: "办公地点说明"}
					return pages[address], adapter.FetchMeta{}, nil
				}),
			}
			sources := append([]ResearchSource(nil), old...)
			content, note, err := r.replaceSources(t.Context(), model.Ticket{Description: "归档与补证"}, body+referenceHeading+list, sources, checks)
			require.NoError(t, err)
			if !tc.success {
				require.Empty(t, content)
				require.NotEmpty(t, note)
				require.Equal(t, old, sources)
				return
			}
			require.Empty(t, note)
			require.Equal(t, guide, sources[0].URL)
			require.Equal(t, old[1], sources[1])
			require.Equal(t, fees, sources[2].URL)
			require.Contains(t, content, "[1] <"+guide+">")
			require.Contains(t, content, "[3] <"+fees+">")
		})
	}
}

func TestLocalResearchOnly(t *testing.T) {
	for _, item := range []model.Ticket{
		{Title: "如何申请年假？", Description: "补充材料和流程"},
		{Title: "补充材料和流程", Description: "去哪里查工资条？"},
		{Title: "密码：", Description: "example123"},
	} {
		require.True(t, localResearchOnly(item))
		_, _, err := (&Researcher{}).research(t.Context(), item)
		require.ErrorIs(t, err, errResearchPrivate)
	}
	require.False(t, localResearchOnly(model.Ticket{Title: "公开劳动法规", Description: "年假天数有哪些国家规定？"}))
}

func TestReplaceSourcesScope(t *testing.T) {
	sources := []ResearchSource{
		{URL: "https://old.example.org/a", Body: "旧资料", Version: &SourceVersion{RequestedURL: "https://entry.example.net"}},
		{URL: "https://other.example.com/b", Body: "保留资料", Version: &SourceVersion{}},
	}
	checks := []sourceCheck{{State: "notice"}, {State: "unchanged"}}
	body := "核对步骤 [1] [2]。"
	list, err := referenceBlock(body, sources)
	require.NoError(t, err)
	content := body + referenceHeading + list
	var calls atomic.Int32
	r := Researcher{
		search: searchFixture(func(query string) []adapter.WebSearchResult {
			require.Equal(t, "公开核对步骤", query)
			return []adapter.WebSearchResult{{URL: "https://entry.example.net/a"}, {URL: "https://new.example.edu/a#one"}, {URL: "https://new.example.edu/a#two"}}
		}),
		fetch: fetchFixture(func(address string) (string, adapter.FetchMeta, error) {
			calls.Add(1)
			return "独立页面", adapter.FetchMeta{FinalURL: "https://another.example.org/b"}, nil
		}),
	}
	for _, question := range []string{"仅查知识库，如何核对？", "公开核对步骤"} {
		got, note, err := r.replaceSources(t.Context(), model.Ticket{Description: question}, content, sources, checks)
		require.NoError(t, err)
		require.Empty(t, got)
		require.NotEmpty(t, note)
	}
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, "旧资料", sources[0].Body)
}

func TestWithdrawalNotice(t *testing.T) {
	for _, tc := range []struct {
		title, body string
		want        bool
	}{
		{"【已撤稿】原文", "旧正文", true},
		{"RETRACTED: Article", "", true},
		{"", "# 规则\n\n**本通知已废止。**", true},
		{"", "This paper has been withdrawn. See erratum.", true},
		{"", "本文未撤回。", false},
		{"", "本文已撤回申请，但仍然有效。", false},
		{"", "This article has been withdrawn? No.", false},
		{"", "> 本文已撤稿。", false},
		{"撤稿流程", "例子中写道：本文已撤稿。", false},
		{"", "标题\n介绍\n附录\n本文已撤稿。", false},
	} {
		require.Equal(t, tc.want, hasWithdrawalNotice(tc.title, tc.body), "%+v", tc)
	}
}

func TestResearchSkipsWithdrawalBeforeEvidenceSelection(t *testing.T) {
	r := Researcher{
		search: searchFixture(func(string) []adapter.WebSearchResult {
			return []adapter.WebSearchResult{{URL: "https://a.example.org"}, {URL: "https://b.example.net"}, {URL: "https://c.example.com"}}
		}),
		fetch: fetchFixture(func(address string) (string, adapter.FetchMeta, error) {
			if strings.Contains(address, "a.example.org") {
				return "本文已撤稿。\n旧证据", adapter.FetchMeta{}, nil
			}
			return "有效证据 " + address, adapter.FetchMeta{}, nil
		}),
	}
	sources, err := r.collectSources(t.Context(), "说明", "如何核验？")
	require.NoError(t, err)
	require.Len(t, sources, 2)
	require.NotContains(t, sources[0].Body, "旧证据")
}

func TestAnchoredSourcesRejectMirroredPages(t *testing.T) {
	body := strings.Repeat("目录", 3000) + "费用标准：每次13元。" + strings.Repeat("附录", 3000)
	r := Researcher{
		search: searchFixture(func(string) []adapter.WebSearchResult {
			return []adapter.WebSearchResult{{URL: "https://docs.example.org/rules#fees"}, {URL: "https://mirror.example.net/copy#other"}, {URL: "https://fees.example.com/fees"}}
		}),
		fetch: fetchFixture(func(address string) (string, adapter.FetchMeta, error) {
			if strings.Contains(address, "fees.example.com") {
				return "补证每次13元。", adapter.FetchMeta{}, nil
			}
			pos := 0
			if strings.HasSuffix(address, "#fees") {
				pos = 6000
			}
			return body, adapter.FetchMeta{AnchorRune: &pos, Anchor: strings.Split(address, "#")[1]}, nil
		}),
	}
	sources, err := r.collectSources(t.Context(), "说明", "收费是多少？")
	require.NoError(t, err)
	require.Len(t, sources, 2)
	require.Contains(t, sources[0].Body, "费用标准：每次13元")
	refs, err := referenceBlock("费用13元 [1] [2]。", sources)
	require.NoError(t, err)
	require.Contains(t, refs, "https://docs.example.org/rules#fees")
	require.NotContains(t, refs, "mirror")
}

func (f searchFixture) Search(_ context.Context, query string, _ int) ([]adapter.WebSearchResult, error) {
	return f(query), nil
}

type fetchFixture func(string) (string, adapter.FetchMeta, error)

func (f fetchFixture) Fetch(_ context.Context, address string) (string, adapter.FetchMeta, error) {
	return f(address)
}

func TestResearchFetchesSourcesInParallelAndKeepsSearchOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			first  = "https://guide.example.com/guide"
			second = "https://manual.example.org/manual"
			final  = "https://docs.example.org/index.html"
			mirror = "https://mirror.example.net/copy"
			third  = "https://docs.example.edu/guide"
		)
		var calls sync.Map
		research := Researcher{
			search: searchFixture(func(query string) []adapter.WebSearchResult {
				if query == "如何验证索引？" {
					return []adapter.WebSearchResult{{URL: first}, {URL: second}, {URL: mirror}}
				}
				return []adapter.WebSearchResult{{URL: first + "#method"}, {URL: third}}
			}),
			fetch: fetchFixture(func(address string) (string, adapter.FetchMeta, error) {
				_, loaded := calls.LoadOrStore(address, true)
				if loaded {
					t.Errorf("重复读取 %s", address)
				}
				switch address {
				case first:
					time.Sleep(150 * time.Millisecond)
					return "第一份正文", adapter.FetchMeta{}, nil
				case second:
					time.Sleep(100 * time.Millisecond)
					return "第二份正文", adapter.FetchMeta{FinalURL: final}, nil
				case mirror:
					time.Sleep(120 * time.Millisecond)
					return " 第一份正文 ", adapter.FetchMeta{}, nil
				default:
					return "第三份正文", adapter.FetchMeta{}, nil
				}
			}),
		}
		start := time.Now()
		sources, err := research.collectSources(t.Context(), "索引", "如何验证索引？")
		require.NoError(t, err)
		version := func(url, body string, ms int) *SourceVersion {
			return &SourceVersion{RequestedURL: url, CheckedAt: start.Add(time.Duration(ms) * time.Millisecond).UTC(), PageSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
		}
		require.Equal(t, []ResearchSource{
			{URL: first, Body: "第一份正文", Version: version(first, "第一份正文", 150)},
			{URL: final, Body: "第二份正文", Version: version(second, "第二份正文", 100)},
			{URL: third, Body: "第三份正文", Version: version(third, "第三份正文", 150)},
		}, sources)
		require.Equal(t, 150*time.Millisecond, time.Since(start))
	})
}

func (f searchFixture) Name() string { return "test-search" }

func TestResearchSwitchesBackendAfterDuplicateEvidence(t *testing.T) {
	first := searchFixture(func(string) []adapter.WebSearchResult {
		return []adapter.WebSearchResult{{URL: "https://docs.example.org/a"}, {URL: "https://mirror.example.net/b"}}
	})
	second := searchFixture(func(string) []adapter.WebSearchResult {
		return []adapter.WebSearchResult{{URL: "https://guide.example.com/c"}}
	})
	chain := adapter.NewSearchChain([]adapter.SearchClient{first, second})
	r := Researcher{search: chain, fetch: fetchFixture(func(address string) (string, adapter.FetchMeta, error) {
		if strings.HasSuffix(address, "/c") {
			return "独立的第二份公开原文", adapter.FetchMeta{}, nil
		}
		return "重复的第一份原文", adapter.FetchMeta{}, nil
	})}
	sources, err := r.collectSources(t.Context(), "公开文档", "版本")
	require.NoError(t, err)
	require.Len(t, sources, 2)
	require.Contains(t, sources[1].URL, "guide.example.com")
}
