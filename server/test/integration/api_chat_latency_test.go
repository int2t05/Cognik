//go:build integration

// Package integration_test 测量真实 HTTP 问答从请求到文本和终态的时间。
package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/tools"
	"cognik/internal/domain/chat/session"
	"cognik/internal/shared/pkg/textutil"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

type chatLatencySample struct {
	answer                     string
	memoryCalls, memoryResults []string
	memoryMutation             bool
	kbResults                  []string
	kbSteps                    []string
	kbQueries                  []string
	kbReads                    [][]int64
	searchReceipts             []string
	fullBodyReads              int
	kbTiming                   kbTimeline
	textBeforeResult           bool
	otherResult                string
	evidence                   string
	firstText                  time.Duration
	tool                       time.Duration
	done                       time.Duration
}

func (s *chatLatencySample) sawFullArticle(kbID, articleID int64) bool {
	source := fmt.Sprintf("kb_id=%d article_id=%d", kbID, articleID)
	for _, result := range s.kbResults {
		// 原始 SSE 回执可能比模型实际收到的文本长。
		for _, match := range passageReceipt.FindAllStringSubmatch(textutil.PrefixBytes(result, agent.ToolResultBytes), -1) {
			if match[1] == source && match[3] == "full_article" {
				return true
			}
		}
	}
	return false
}

func TestKBFullArticleReceipt(t *testing.T) {
	full := "[1] ranking_score=0.9\n    source: kb_id=2 article_id=12\n    正文\n    coverage=full_article"
	sample := chatLatencySample{kbResults: []string{full + "\n[2] ranking_score=0.8\n    source: kb_id=2 article_id=5\n    正文\n    coverage=passage"}}
	require.True(t, sample.sawFullArticle(2, 12))
	require.False(t, sample.sawFullArticle(1, 12))
	require.False(t, sample.sawFullArticle(2, 1))
	require.False(t, sample.sawFullArticle(2, 5))
	sample.kbResults = []string{strings.Replace(full, "正文", strings.Repeat("甲", 800), 1)}
	require.False(t, sample.sawFullArticle(2, 12))
}

// kbTimeline 按首字前的知识库事件划分等待区间。其他工具与模型时间均归在查库之外。
type kbTimeline struct {
	before, active, between, after time.Duration
	start, end                     time.Duration
	inflight                       int
}

func (k *kbTimeline) call(at time.Duration) {
	if k.inflight == 0 {
		if k.end == 0 {
			k.before = at
		} else {
			k.between += at - k.end
		}
		k.start = at
	}
	k.inflight++
}

func (k *kbTimeline) result(at time.Duration) {
	k.inflight--
	if k.inflight == 0 {
		k.active += at - k.start
		k.end = at
	}
}

// first 以可见文字为截止点，未完成的查库只计已等待部分。
func (k *kbTimeline) first(at time.Duration) {
	switch {
	case k.inflight > 0:
		k.active += at - k.start
	case k.end > 0:
		k.after = at - k.end
	default:
		k.before = at
	}
}

func TestKBTimeline(t *testing.T) {
	var k kbTimeline
	k.call(2)
	k.call(3)
	k.result(6)
	k.result(7)
	k.call(10)
	k.result(11)
	k.first(15)
	require.Equal(t, []time.Duration{2, 6, 3, 4}, []time.Duration{k.before, k.active, k.between, k.after})
	var early kbTimeline
	early.call(2)
	early.first(4)
	require.Equal(t, time.Duration(2), early.active)
	require.Zero(t, early.after)
	var direct kbTimeline
	direct.first(9)
	require.Equal(t, time.Duration(9), direct.before)
}

// TestAPI_ChatLatency 以独立线程测量直接回答和经过知识库的问答。
func TestAPI_ChatLatency(t *testing.T) {
	if os.Getenv("COGNIK_API_TEST_DB") == "" {
		t.Skip("显式指定独立的 COGNIK_API_TEST_DB 后运行容量测试")
	}
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "latency-kb")
	require.EqualValues(t, 1, kbID, "模型替身查询第一个知识库")
	articleID := ts.seedArticle(t, kbID, "检索验收", "检索验收 用于验证工具引用和流式回答时间。")
	article := fmt.Sprintf("/api/v1/admin/articles/%d", articleID)
	assertOK(t, ts.doAuth(t, http.MethodPost, article+"/submit-review", nil))
	assertOK(t, ts.doOperator(t, http.MethodPost, article+"/review", map[string]bool{"approved": true}))
	assertOK(t, ts.doAuth(t, http.MethodPost, article+"/publish", nil))
	require.Eventually(t, func() bool {
		var count int64
		return ts.DB.Table("knowledge_articles").Where("id = ? AND process_status = 'completed'", articleID).
			Count(&count).Error == nil && count == 1
	}, 5*time.Second, 50*time.Millisecond)

	newThread := func(t *testing.T) string {
		data := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		return fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(data["id"].(float64)))
	}
	client := &http.Client{Timeout: 10 * time.Second}
	source := fmt.Sprintf("article_id=%d", articleID)
	ctx := t.Context()
	_, err := sampleChatLatency(ctx, client, newThread(t), ts.AdminToken, "对话检索验收", "kb", source)
	require.NoError(t, err, "预热知识库索引和连接")

	// 模型替身不会主动检索，显式命令必须通过常规工具链取得本轮证据。
	for _, question := range []string{"请检索 latency-kb：检索验收", "重新查询latency-kb知识库，检索验收"} {
		explicit, err := sampleChatLatency(ctx, client, newThread(t), ts.AdminToken, question, "kb", source)
		require.NoError(t, err)
		require.Contains(t, explicit.evidence, source)
		require.Contains(t, explicit.evidence, "coverage=full_article")
		require.False(t, explicit.textBeforeResult)
		require.Len(t, explicit.kbSteps, 1)
		require.True(t, strings.HasPrefix(explicit.kbSteps[0], "search="))
	}
	for _, question := range []string{"不要检索 latency-kb：检索验收", "查询 latency-kb：", "搜索 latency-kb-2：检索验收", "检索 latency-kb 和其他库：检索验收"} {
		skip, err := sampleChatLatency(ctx, client, newThread(t), ts.AdminToken, question, "", "")
		require.NoError(t, err)
		require.Empty(t, skip.kbSteps)
	}

	for _, scenario := range []struct{ name, question, source string }{
		{"直接回答", "测试直接回答速度", ""},
		{"知识库问答", "对话检索验收", source},
	} {
		for _, workers := range []int{1, 4, 8} {
			t.Run(fmt.Sprintf("%s/%d并发", scenario.name, workers), func(t *testing.T) {
				const requests = 24
				paths := make([]string, requests)
				for i := range paths {
					paths[i] = newThread(t)
				}
				var group errgroup.Group
				group.SetLimit(workers)
				results := make([]chatLatencySample, requests)
				for i, path := range paths {
					group.Go(func() error {
						var err error
						results[i], err = sampleChatLatency(t.Context(), client, path, ts.AdminToken, scenario.question, "kb", scenario.source)
						return err
					})
				}
				require.NoError(t, group.Wait())
				reportChatLatency(t, "首字", results, func(s chatLatencySample) time.Duration { return s.firstText })
				if scenario.source != "" {
					reportChatLatency(t, "工具", results, func(s chatLatencySample) time.Duration { return s.tool })
				}
				reportChatLatency(t, "终态", results, func(s chatLatencySample) time.Duration { return s.done })
			})
		}
	}
}

// TestAPI_ChatFilteredRevision 在同一批会话中核对更新前后的知识来源、筛选与充分性。
func TestAPI_ChatFilteredRevision(t *testing.T) {
	if os.Getenv("COGNIK_API_TEST_DB") == "" {
		t.Skip("请指定独立的 COGNIK_API_TEST_DB")
	}
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "filtered-revision")
	require.EqualValues(t, 1, kbID)
	publish := func(id int64, title, body, kind, region string) {
		t.Helper()
		path := fmt.Sprintf("/api/v1/admin/articles/%d", id)
		assertOK(t, ts.doAuth(t, http.MethodPut, path, map[string]any{
			"title": title, "content": "检索验收 " + body, "article_type": kind, "tags": []string{region},
		}))
		assertOK(t, ts.doAuth(t, http.MethodPost, path+"/submit-review", nil))
		assertOK(t, ts.doOperator(t, http.MethodPost, path+"/review", map[string]bool{"approved": true}))
		assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
		require.Eventually(t, func() bool {
			var count int64
			return ts.DB.Table("knowledge_articles").Where("id = ? AND process_status = 'completed'", id).
				Count(&count).Error == nil && count == 1
		}, 5*time.Second, 50*time.Millisecond)
	}
	const title = "资料归档指南"
	id := ts.seedArticle(t, kbID, title, "待编排")
	publish(id, title, "旧版保留三个月", "guide", "东区")
	publish(ts.seedArticle(t, kbID, "归档笔记", "待编排"), "归档笔记", "笔记保留两个月", "note", "西区")
	publish(ts.seedArticle(t, kbID, "其他地区", "待编排"), "其他地区", "南区保留六个月", "guide", "南区")

	paths := make([]string, 24)
	for i := range paths {
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		paths[i] = fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
	}
	client := &http.Client{Timeout: 10 * time.Second}
	ask := func(question, wantBody, level string) {
		t.Helper()
		expected := fmt.Sprintf("source: kb_id=%d article_id=%d", kbID, id)
		if wantBody == "" {
			expected = "无检索结果"
		}
		samples := make([]chatLatencySample, len(paths))
		for i, path := range paths {
			sample, err := sampleChatLatency(t.Context(), client, path, ts.AdminToken, question, "kb", expected)
			require.NoError(t, err)
			require.Contains(t, sample.evidence, "[sufficiency: "+level+"]")
			if wantBody == "" {
				require.NotContains(t, sample.evidence, "article_id=")
			} else {
				require.Contains(t, sample.evidence, wantBody)
				require.Contains(t, sample.evidence, "coverage=full_article")
				require.True(t, strings.HasSuffix(strings.TrimSpace(sample.evidence), expected))
				require.Equal(t, 1, strings.Count(sample.evidence, "article_id="))
			}
			if wantBody != "旧版保留三个月" {
				require.NotContains(t, sample.evidence, "旧版保留三个月")
			}
			samples[i] = sample
		}
		t.Logf("%s %s", question, level)
		reportChatLatency(t, "首字", samples, func(s chatLatencySample) time.Duration { return s.firstText })
		reportChatLatency(t, "工具", samples, func(s chatLatencySample) time.Duration { return s.tool })
		reportChatLatency(t, "终态", samples, func(s chatLatencySample) time.Duration { return s.done })
	}
	ask("查东区归档指南", "旧版保留三个月", "strong")
	assertOK(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/disable", id), nil))
	publish(id, title, "新版保留十二个月", "guide", "西区")
	ask("查东区归档指南", "", "weak")
	ask("查西区归档指南", "新版保留十二个月", "strong")
	ask("降级查询西区归档指南", "新版保留十二个月", "ambiguous")
}

func sampleChatLatency(ctx context.Context, client *http.Client, endpoint, token, question, toolName, expectedSource string) (chatLatencySample, error) {
	var sample chatLatencySample
	payload, _ := json.Marshal(map[string]string{"question": question})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return sample, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return sample, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return sample, fmt.Errorf("问答返回 HTTP %d", resp.StatusCode)
	}

	var toolStart time.Duration
	var toolID string
	var answer strings.Builder
	// 用调用顺序关联并行搜索，避免回执乱序改变新增证据的归属。
	type kbCall struct {
		index      int
		Action     string  `json:"action"`
		Query      string  `json:"query"`
		KBID       int64   `json:"kb_id"`
		ArticleID  int64   `json:"article_id"`
		ArticleIDs []int64 `json:"article_ids"`
		started    time.Duration
	}
	kbCalls := map[string]kbCall{}
	memoryIDs := map[string]bool{}
	var lastEvent string
	var lastAt time.Duration
	stream := bufio.NewScanner(resp.Body)
	for stream.Scan() {
		elapsed := time.Since(started)
		raw, ok := bytes.CutPrefix(stream.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		var event session.StreamEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			return sample, err
		}
		lastEvent, lastAt = event.Type, elapsed
		switch event.Type {
		case agent.EventToken:
			if event.TaskID == "" {
				answer.WriteString(event.Content)
			}
			if event.TaskID == "" && sample.firstText == 0 && event.Content != "" {
				sample.firstText = elapsed
				sample.kbTiming.first(elapsed)
			}
		case agent.EventToolCall:
			if event.Label == "memory" {
				var args struct {
					Action string `json:"action"`
				}
				if json.Unmarshal([]byte(event.Content), &args) == nil {
					switch args.Action {
					case "remember", "forget", "update":
						sample.memoryMutation = true
					}
				}
			}
			if toolName == "memory" && event.TaskID == "" && event.Label == "memory" && event.ID != "" {
				memoryIDs[event.ID] = true
				sample.memoryCalls = append(sample.memoryCalls, event.Content)
			}
			if event.TaskID == "" && event.Label == "kb" && event.ID != "" {
				var call kbCall
				if err := json.Unmarshal([]byte(event.Content), &call); err != nil {
					return sample, fmt.Errorf("解析知识库工具参数: %w", err)
				}
				if sample.firstText == 0 {
					sample.kbTiming.call(elapsed)
				}
				// 只统计调用前已收到同库同文全文的单篇读取，避免误计并行调用和批量摘要。
				if call.Action == "get" && len(call.ArticleIDs) == 0 && sample.sawFullArticle(call.KBID, call.ArticleID) {
					sample.fullBodyReads++
				}
				if call.Action == "search" {
					call.index = len(sample.kbQueries)
					sample.kbQueries = append(sample.kbQueries, call.Query)
					sample.searchReceipts = append(sample.searchReceipts, "")
				}
				if call.Action == "get" {
					ids := call.ArticleIDs
					if len(ids) == 0 {
						ids = []int64{call.ArticleID}
					}
					sample.kbReads = append(sample.kbReads, ids)
				}
				call.started = elapsed
				kbCalls[event.ID] = call
			}
			if event.TaskID == "" && event.Label == toolName && event.ID != "" && toolStart == 0 {
				toolID = event.ID
				toolStart = elapsed
			}
		case agent.EventToolResult:
			if memoryIDs[event.ID] {
				sample.memoryResults = append(sample.memoryResults, event.Content)
			}
			if call, ok := kbCalls[event.ID]; event.TaskID == "" && ok {
				sample.kbSteps = append(sample.kbSteps, fmt.Sprintf("%s=%s", call.Action, elapsed-call.started))
				if sample.firstText == 0 {
					sample.kbTiming.result(elapsed)
				}
				delete(kbCalls, event.ID)
				if call.Action == "search" {
					sample.searchReceipts[call.index] = event.Content
				}
				sample.kbResults = append(sample.kbResults, event.Content)
			}
			// 派发确认只表示任务已启动，完成回执使用任务 ID。
			if toolName == "dispatch_subagent" && toolID != "" && event.ID == toolID && event.TaskID != "" && event.ID != event.TaskID {
				toolID = event.TaskID
				continue
			}
			if toolStart > 0 && event.ID == toolID && expectedSource != "" && strings.Contains(event.Content, expectedSource) {
				sample.evidence = event.Content
				sample.tool = elapsed - toolStart
				sample.textBeforeResult = sample.firstText != 0
			} else if event.TaskID == "" {
				sample.otherResult = event.Content
			}
		case agent.EventDone:
			sample.done = elapsed
			sample.answer = answer.String()
		case agent.EventError:
			return sample, fmt.Errorf("问答失败：%s", event.Error)
		}
	}
	if err := stream.Err(); err != nil {
		return sample, fmt.Errorf("读取问答流失败，末事件=%s 到达=%s 静默=%s 首字=%s 查库=%v 未返回=%d: %w", lastEvent, lastAt, time.Since(started)-lastAt, sample.firstText, sample.kbSteps, len(kbCalls), err)
	}
	if sample.firstText == 0 || sample.done < sample.firstText || (expectedSource != "" && sample.tool <= 0) {
		return sample, fmt.Errorf("缺少文本、终态或指定来源的检索结果")
	}
	return sample, nil
}

func reportChatLatency(t *testing.T, name string, samples []chatLatencySample, selectTime func(chatLatencySample) time.Duration) {
	t.Helper()
	values := make([]time.Duration, len(samples))
	for i, sample := range samples {
		values[i] = selectTime(sample)
	}
	slices.Sort(values)
	t.Logf("%s n=%d p50=%s p95=%s", name, len(values),
		values[(len(values)+1)/2-1].Round(100*time.Microsecond),
		values[(len(values)*95+99)/100-1].Round(100*time.Microsecond))
}

// TestAPI_ChatMemory 通过独立线程核对门户回执和模型收到的记忆。
func TestAPI_ChatMemory(t *testing.T) {
	if os.Getenv("COGNIK_API_TEST_DB") == "" {
		t.Skip("请指定独立的 COGNIK_API_TEST_DB")
	}
	results := make(chan string, 1)
	ts := startAPITestServerWithModels(t, nil, func(w http.ResponseWriter, r *http.Request, role, content string) bool {
		if role == "tool" {
			select {
			case results <- content:
			default:
				t.Error("出现额外的记忆调用")
			}
			return false
		}
		if role != "user" {
			return false
		}
		args := map[string]string{"scope": "global", "key": "archive"}
		switch content {
		case "列表":
			args["action"] = "list"
		case "写入":
			args["action"], args["text"] = "remember", "归档周期三个月"
		case "更新":
			args["action"], args["text"] = "update", "归档周期十二个月"
		case "遗忘":
			args["action"] = "forget"
		default:
			args["action"], args["query"] = "recall", "  归档周期  "
		}
		data, _ := json.Marshal(args)
		fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_memory","type":"function","function":{"name":"memory","arguments":%q}}]}}]}`+"\n\n", data)
		fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
		return true
	})
	defer ts.close()
	client := &http.Client{Timeout: 10 * time.Second}
	steps := []struct{ name, token, want string }{
		{"写入", ts.AdminToken, "记忆已写入"},
		{"列表", ts.AdminToken, "[1] archive"},
		{"跨会话", ts.AdminToken, "归档周期三个月"},
		{"跨账号", ts.ReporterToken, "无相关记忆"},
		{"更新", ts.AdminToken, "记忆已更新"},
		{"更新后", ts.AdminToken, "归档周期十二个月"},
		{"遗忘", ts.AdminToken, "记忆已标记失效"},
		{"遗忘后", ts.AdminToken, "无相关记忆"},
	}
	samples := make(map[string][]chatLatencySample)
	for range 24 {
		for _, step := range steps {
			thread := assertOK(t, ts.do(t, http.MethodPost, threadsPath, map[string]string{}, step.token))["data"].(map[string]any)
			endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
			sample, err := sampleChatLatency(t.Context(), client, endpoint, step.token, step.name, "memory", step.want)
			require.Len(t, results, 1, step.name)
			result := <-results
			require.Contains(t, result, step.want, step.name)
			require.NoError(t, err, step.name)
			require.Equal(t, result, sample.evidence, step.name)
			if step.name == "更新后" || step.name == "跨会话" {
				require.Equal(t, "[1] score=1.000 archive.md\n    "+step.want, result)
			}
			if step.want == "无相关记忆" {
				require.Equal(t, step.want, result)
			}
			samples[step.name] = append(samples[step.name], sample)
		}
	}
	for _, step := range steps {
		group := samples[step.name]
		reportChatLatency(t, step.name+"工具", group, func(s chatLatencySample) time.Duration { return s.tool })
		reportChatLatency(t, step.name+"首字", group, func(s chatLatencySample) time.Duration { return s.firstText })
		reportChatLatency(t, step.name+"终态", group, func(s chatLatencySample) time.Duration { return s.done })
	}
}

// TestAPI_ChatMemoryHistory 用回显模型逐条核对独立会话的来源和正文。
func TestAPI_ChatMemoryHistory(t *testing.T) {
	if os.Getenv("COGNIK_API_TEST_DB") == "" {
		t.Skip("请指定隔离测试库")
	}
	root := t.TempDir()
	ts := startAPITestServerWithModels(t, nil, func(w http.ResponseWriter, _ *http.Request, role, content string) bool {
		switch role {
		case "user":
			args, _ := json.Marshal(map[string]string{"action": "recall", "scope": "global", "query": content})
			fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_history","type":"function","function":{"name":"memory","arguments":%q}}]}}]}`+"\n\n", args)
			fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
		case "tool":
			fmt.Fprintf(w, `data: {"choices":[{"delta":{"content":%q}}]}`+"\n\n", content)
			fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		default:
			return false
		}
		return true
	}, func(reg *agent.ToolRegistry, _ string) {
		reg.Register(tools.NewMemoryTool(tools.NewFileMemoryStore(root, 20)))
	})
	defer ts.close()
	dir := filepath.Join(agent.AccountMemoryRoot(root, ts.AdminID), "global")
	require.NoError(t, os.MkdirAll(dir, 0700))
	body := func(i int) string { return fmt.Sprintf("归档项目%04d 的保留期为 %d 个月", i, i%36+1) }
	for i := range 1000 {
		data := "---\ndescription: " + strings.Repeat("项目记录", 40) + "\n---\n" + body(i)
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("note-%04d.md", i)), []byte(data), 0600))
	}
	client := &http.Client{Timeout: 10 * time.Second}
	for _, workers := range []int{1, 4} {
		const n = 24
		samples := make([]chatLatencySample, n)
		paths := make([]string, n)
		for i := range paths {
			thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
			paths[i] = fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
		}
		var group errgroup.Group
		group.SetLimit(workers)
		for i, path := range paths {
			group.Go(func() error {
				id := 1000 - n + i
				source := fmt.Sprintf("note-%04d.md", id)
				sample, err := sampleChatLatency(t.Context(), client, path, ts.AdminToken, fmt.Sprintf("归档项目%04d", id), "memory", source)
				if err != nil {
					return err
				}
				want := "[1] score=1.000 " + source + "\n    " + body(id)
				if sample.evidence != want || sample.answer != want || sample.textBeforeResult {
					return fmt.Errorf("来源或回执不符 %s: %q %q", source, sample.evidence, sample.answer)
				}
				samples[i] = sample
				return nil
			})
		}
		require.NoError(t, group.Wait())
		name := fmt.Sprintf("千文件%d并发", workers)
		reportChatLatency(t, name+"工具", samples, func(s chatLatencySample) time.Duration { return s.tool })
		reportChatLatency(t, name+"首字", samples, func(s chatLatencySample) time.Duration { return s.firstText })
		reportChatLatency(t, name+"终态", samples, func(s chatLatencySample) time.Duration { return s.done })
	}
}
