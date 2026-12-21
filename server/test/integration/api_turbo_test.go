//go:build integration

// Package integration_test 验证 Turbo 从真实对话检索到后台提单的链路。
package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/agent/llm"
	"cognik/internal/domain/system/audit"
	systemconfig "cognik/internal/domain/system/config"
	"cognik/internal/domain/ticket"
	"cognik/internal/domain/turbo"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/database"
	"cognik/internal/infra/runtime"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/model"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	turboPrivateQuestion  = "项目归档服务 172.20.42.15 的配置是什么？"
	turboPersonalQuestion = "我忘记了上次把项目资料放在哪个文件夹。"
	turboEvidenceQuestion = "如何为仍在运行的公开资料目录核对归档完整性？"
)

type turboSearch struct {
	replacement atomic.Bool
	started     chan struct{}
	release     chan struct{}
	calls       atomic.Int32
}

func (s *turboSearch) Search(ctx context.Context, _ string, _ int) ([]adapter.WebSearchResult, error) {
	if s.calls.Add(1) == 1 {
		close(s.started)
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if s.replacement.Load() {
		return []adapter.WebSearchResult{
			{URL: "https://mirror.example.com/index"},
			{URL: "https://archive.example.edu/check"},
		}, nil
	}
	return []adapter.WebSearchResult{
		{URL: "https://docs.example.org/index"},
		{URL: "https://mirror.example.com/index"},
		{URL: "https://guide.example.net/index"},
	}, nil
}

type turboFetch struct{}

type sourceProbe func(context.Context, string) (string, adapter.FetchMeta, error)

func (p sourceProbe) Fetch(ctx context.Context, url string) (string, adapter.FetchMeta, error) {
	return p(ctx, url)
}

func (turboFetch) Fetch(_ context.Context, target string) (string, adapter.FetchMeta, error) {
	final := target
	body := "取回的测试资料：抽查遗漏结果后记录未覆盖的条目。"
	if target == "https://docs.example.org/index" {
		final = "https://docs.example.org/verified"
		body = "取回的测试资料： 执行检索验收后核对索引覆盖率。"
	} else if target == "https://mirror.example.com/index" {
		body = "取回的测试资料：\n\n执行检索验收后核对索引覆盖率。"
	}
	return body, adapter.FetchMeta{FinalURL: final, ETag: `"fixture-version"`, LastModified: "Wed, 21 Oct 2015 07:28:00 GMT"}, nil
}

type interruptedTurboSearch struct{ calls atomic.Int32 }

func (s *interruptedTurboSearch) Search(context.Context, string, int) ([]adapter.WebSearchResult, error) {
	if s.calls.Add(1) <= 4 {
		return nil, errors.New("测试搜索服务暂不可用")
	}
	return []adapter.WebSearchResult{{URL: "https://docs.example.org/index"}}, nil
}

func TestAPI_TurboResearchHandsOffExhaustedAndPrivateTickets(t *testing.T) {
	ctx := t.Context()
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "turbo-handoff")
	writer := audit.NewAuditService(audit.NewAuditRepo(ts.DB))
	mode := systemconfig.NewTurboMode(ts.DB, writer)
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(ts.DB), writer, runtime.NewGormTxManager(ts.DB), nil, nil, nil)
	require.NoError(t, mode.Set(ctx, ts.AdminID, true))
	create := func(title, description string) int64 {
		t.Helper()
		var id int64
		require.NoError(t, ts.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var err error
			id, err = tickets.CreateTurboTicket(ctx, tx, ts.AdminID, kbID, title, description)
			return err
		}))
		return id
	}
	load := func(id int64) model.Ticket {
		t.Helper()
		var item model.Ticket
		require.NoError(t, ts.DB.First(&item, id).Error)
		return item
	}
	assertHandoff := func(id int64, attempts int, reason string) {
		t.Helper()
		item := load(id)
		require.EqualValues(t, model.TicketStatusPending, item.Status)
		require.Equal(t, "needs_attention", item.TurboReview)
		require.Equal(t, attempts, item.TurboAttempts)
		require.Empty(t, item.TurboClaim)
		require.Nil(t, item.TurboReadyAt)
		var records []model.TicketRecord
		require.NoError(t, ts.DB.Where("ticket_id = ? AND action = ?", id, "turbo_research_attention").Find(&records).Error)
		require.Len(t, records, 1)
		require.Contains(t, records[0].Content, reason)
		var auditCount int64
		require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("target_id = ? AND action = ?", id, "ticket.turbo.research_needs_attention").Count(&auditCount).Error)
		require.EqualValues(t, 1, auditCount)
	}
	search := &interruptedTurboSearch{}
	var modelCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		modelCalls.Add(1)
		http.Error(w, "样本不应调用调研模型", http.StatusBadRequest)
	}))
	defer provider.Close()
	client := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	worker := turbo.NewResearcher(ts.DB, mode, tickets, ts.knowledgeSvc, search, turboFetch{}, func() *llm.ChatModel { return client })

	retries := create("来源不足", "如何完成一项公共验收？")
	for attempt := 1; attempt <= 2; attempt++ {
		require.NoError(t, worker.ProcessOne(ctx))
		item := load(retries)
		require.EqualValues(t, model.TicketStatusPending, item.Status)
		require.Empty(t, item.TurboReview)
		require.Equal(t, attempt, item.TurboAttempts)
		require.NotNil(t, item.TurboReadyAt)
		require.True(t, item.TurboReadyAt.After(time.Now()))
		require.NoError(t, worker.ProcessOne(ctx))
		require.EqualValues(t, attempt*2, search.calls.Load(), "退避期间不应再调用搜索")
		require.NoError(t, ts.DB.Model(&item).Update("turbo_ready_at", time.Now().Add(-time.Minute)).Error)
	}
	require.NoError(t, worker.ProcessOne(ctx))
	assertHandoff(retries, 3, "独立可读取来源不足")

	private := create("内部地址", "localhost 的本机设置")
	require.NoError(t, worker.ProcessOne(ctx))
	assertHandoff(private, 1, "不宜自动外发")

	expired := create("调研租约过期", "如何完成一次常规校验？")
	publishing := create("文档租约过期", "如何提交一份常规复核？")
	past := time.Now().Add(-time.Minute)
	for _, id := range []int64{expired, publishing} {
		require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", id).Updates(map[string]any{
			"status": model.TicketStatusProcessing, "turbo_attempts": 3, "turbo_claim": "fixture-expired", "turbo_ready_at": past,
		}).Error)
	}
	article := model.KnowledgeArticle{KBID: kbID, Title: "已核准的文档", Status: model.ArticleStatusApproved}
	require.NoError(t, ts.DB.Create(&article).Error)
	require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", publishing).Updates(map[string]any{
		"related_article_id": article.ID, "turbo_review": "approved",
	}).Error)
	require.NoError(t, worker.ProcessOne(ctx))
	require.NoError(t, worker.ProcessOne(ctx))
	assertHandoff(expired, 3, "达到上限")
	publishedStage := load(publishing)
	require.EqualValues(t, model.TicketStatusProcessing, publishedStage.Status)
	require.Equal(t, "fixture-expired", publishedStage.TurboClaim)
	require.Equal(t, "approved", publishedStage.TurboReview)
	path := fmt.Sprintf("/api/v1/admin/tickets/%d/status", retries)
	assertOK(t, ts.doAuth(t, http.MethodPatch, path, map[string]string{"action": model.TicketActionStart}))
	require.EqualValues(t, model.TicketStatusProcessing, load(retries).Status)
	require.NoError(t, worker.ProcessOne(ctx))
	require.EqualValues(t, 6, search.calls.Load())
	require.Zero(t, modelCalls.Load())
}

func TestAPI_TurboFromQuestionToIndexedArticle(t *testing.T) {
	for _, signal := range []string{"gone", "notice"} {
		t.Run(signal, func(t *testing.T) { testTurboArticleLifecycle(t, signal) })
	}
}

func testTurboArticleLifecycle(t *testing.T, withdrawalSignal string) {
	// 留出十秒补搜和二十秒起草预算，让两次搜索与草稿重写都走到。
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "turbo-research")
	writer := audit.NewAuditService(audit.NewAuditRepo(ts.DB))
	mode := systemconfig.NewTurboMode(ts.DB, writer)
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(ts.DB), writer, runtime.NewGormTxManager(ts.DB), nil, nil, nil)
	ask := func() string {
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		path := fmt.Sprintf("%s/%d/stream", threadsPath, int64(thread["id"].(float64)))
		_, events := ts.doSSE(t, path, map[string]string{"question": "对话检索验收"})
		require.Contains(t, string(events), `"type":"done"`)
		return string(events)
	}
	search := &turboSearch{started: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	defer release.Do(func() { close(search.release) })
	var forgeRevisedQuote atomic.Bool
	var revisionCalls atomic.Int32
	var draftCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var input struct{ Messages []llm.Message }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Messages) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		prompt := input.Messages[0].Content
		for _, message := range input.Messages {
			if strings.Contains(message.Content, "fixture-version") || strings.Contains(message.Content, "page_sha256") {
				t.Error("来源版本元数据不应发送到模型")
			}
		}
		reply := "## 验证方法\n使用 检索验收 核对索引覆盖率 [1]，再复核遗漏结果 [2]。"
		if strings.Contains(prompt, "独立的知识文档复核员") {
			const paragraphProofs = `{"block":1,"source":1,"quote":"执行检索验收后核对索引覆盖率"},{"block":1,"source":2,"quote":"抽查遗漏结果后记录未覆盖的条目"}`
			if strings.Contains(input.Messages[1].Content, "新增重要条件") {
				revisionCalls.Add(1)
				if strings.Contains(prompt, "revised_body") {
					reply = `{"approved":false,"reason":"incomplete","revised_body":"核对覆盖率时注意新增重要条件 [1]，抽查遗漏结果后记录未覆盖的条目 [2]。"}`
				} else if strings.Contains(input.Messages[1].Content, "例外条件") {
					reply = `{"approved":true,"proofs":[{"block":1,"source":1,"quote":"该引文并不存在于原始证据中"},{"block":1,"source":2,"quote":"抽查遗漏结果后记录未覆盖的条目"}]}`
				} else {
					reply = `{"approved":true,"proofs":[{"block":1,"source":1,"quote":"核对索引覆盖率。新增重要条件"},{"block":1,"source":2,"quote":"抽查遗漏结果后记录未覆盖的条目"}]}`
				}
			} else if strings.Contains(input.Messages[1].Content, "两份索引报告互相矛盾") {
				reply = `{"approved":false,"reason":"source_conflict","revised_body":"任选一种结论 [1] [2]。"}`
			} else if strings.Contains(input.Messages[1].Content, "可公开的索引报告") {
				reply = `{"approved":true,"reason":"privacy","proofs":[` + paragraphProofs + "]}"
			} else if strings.Contains(prompt, "revised_body") {
				reply = `{"approved":true,"revised_body":"## 索引验证\n执行 检索验收 后核对覆盖率 [1]，并抽查遗漏 [2]。\n\n| 操作 | 结果 |\n| --- | --- |\n| 记录 | 未覆盖的条目 [2] |","proofs":[` + paragraphProofs + "]}"
			} else if forgeRevisedQuote.Load() {
				reply = `{"approved":true,"proofs":[` + paragraphProofs + `,{"block":2,"source":2,"quote":"抽查十条结果即可证明全量覆盖"}]}`
			} else {
				reply = `{"approved":true,"proofs":[` + paragraphProofs + `,{"block":2,"source":2,"quote":"抽查遗漏结果后记录未覆盖的条目"}]}`
			}
		} else if strings.Contains(prompt, "挑选可以复用的研究题目") {
			reply = `{"eligible":true,"title":"索引验证","question":"如何验证索引覆盖率？"}`
		} else {
			switch draftCalls.Add(1) {
			case 1:
				reply = "一段缺少引用的说明。\n\n" + reply
			case 2:
				if !strings.Contains(prompt, "第 1 个正文单元缺少引用") {
					http.Error(w, "重写请求缺少本地校验结果", http.StatusBadRequest)
					return
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
			map[string]any{"message": map[string]string{"content": reply}},
		}})
	}))
	defer provider.Close()
	client := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	kb := ts.knowledgeSvc
	worker := turbo.NewResearcher(ts.DB, mode, tickets, kb, search, turboFetch{}, func() *llm.ChatModel { return client })
	require.NoError(t, worker.ProcessOne(ctx))
	require.Zero(t, search.calls.Load())
	require.NoError(t, mode.Set(ctx, ts.AdminID, true))
	ask()
	discovery := turbo.NewDiscovery(ts.DB, mode, tickets, func() *llm.ChatModel { return client })
	require.NoError(t, discovery.ProcessOne(ctx))
	var proposed model.Ticket
	require.NoError(t, ts.DB.Where("source = ?", model.TicketSourceTurbo).Take(&proposed).Error)
	ticketID := proposed.ID
	done := make(chan error, 1)
	go func() { done <- worker.ProcessOne(ctx) }()
	select {
	case <-search.started:
	case <-ctx.Done():
		t.Fatal("调研未领取工单")
	}
	require.NoError(t, worker.ProcessOne(ctx))
	require.EqualValues(t, 1, search.calls.Load())
	// 审计写入失败时，草稿、凭证和工单关联必须一起回滚。
	require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs ADD CONSTRAINT fixture_no_research_audit CHECK (action <> 'ticket.turbo.research_draft') NOT VALID").Error)
	defer func() {
		require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT IF EXISTS fixture_no_research_audit").Error)
	}()
	release.Do(func() { close(search.release) })
	require.Error(t, <-done)
	require.EqualValues(t, 2, draftCalls.Load())
	require.EqualValues(t, 2, search.calls.Load(), "重写复用已抓取的来源")
	var uncommitted int64
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Count(&uncommitted).Error)
	require.Zero(t, uncommitted)
	require.NoError(t, ts.DB.Model(&model.AgentDraftReceipt{}).Count(&uncommitted).Error)
	require.Zero(t, uncommitted)
	require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT fixture_no_research_audit").Error)
	require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", ticketID).Update("turbo_ready_at", time.Now().Add(-time.Minute)).Error)
	require.NoError(t, worker.ProcessOne(ctx))
	require.NoError(t, worker.ProcessOne(ctx))
	var item model.Ticket
	require.NoError(t, ts.DB.First(&item, ticketID).Error)
	require.Equal(t, model.TicketStatusProcessing, item.Status)
	require.NotNil(t, item.RelatedArticleID)
	require.Contains(t, string(item.TurboEvidence), "取回的测试资料")
	var persisted []turbo.ResearchSource
	require.NoError(t, json.Unmarshal(item.TurboEvidence, &persisted))
	require.Len(t, persisted, 2)
	require.NotNil(t, persisted[0].Version)
	require.Equal(t, "https://docs.example.org/index", persisted[0].Version.RequestedURL)
	require.Equal(t, "https://docs.example.org/verified", persisted[0].URL)
	require.Equal(t, `"fixture-version"`, persisted[0].Version.ETag)
	require.Equal(t, "Wed, 21 Oct 2015 07:28:00 GMT", persisted[0].Version.LastModified)
	require.False(t, persisted[0].Version.CheckedAt.IsZero())
	require.Len(t, persisted[0].Version.PageSHA256, 64)
	require.NotContains(t, string(item.TurboEvidence), "https://mirror.example.com/index")
	var draft model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&draft, *item.RelatedArticleID).Error)
	require.Equal(t, model.ArticleStatusDraft, draft.Status)
	require.Contains(t, draft.Content, "[2]")
	require.Contains(t, draft.Content, "https://guide.example.net/index")
	require.Contains(t, draft.Content, "https://docs.example.org/verified")
	require.NotContains(t, draft.Content, "https://docs.example.org/index")
	var draftCount, receiptCount int64
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Count(&draftCount).Error)
	require.NoError(t, ts.DB.Model(&model.AgentDraftReceipt{}).Where("article_id = ?", draft.ID).Count(&receiptCount).Error)
	require.EqualValues(t, 1, draftCount)
	require.EqualValues(t, 1, receiptCount)

	curator := turbo.NewCurator(ts.DB, mode, tickets, kb, func() *llm.ChatModel { return client })
	require.NoError(t, curator.ProcessOne(ctx))
	require.NoError(t, ts.DB.First(&draft, draft.ID).Error)
	require.Equal(t, model.ArticleStatusApproved, draft.Status)
	require.Contains(t, draft.Content, "抽查遗漏")
	require.Contains(t, draft.Content, "| 记录 | 未覆盖的条目 [2] |")
	require.NoError(t, mode.Set(ctx, ts.AdminID, false))
	require.NoError(t, curator.ProcessOne(ctx))
	require.NoError(t, ts.DB.First(&draft, draft.ID).Error)
	require.Equal(t, model.ArticleStatusApproved, draft.Status)
	require.NoError(t, mode.Set(ctx, ts.AdminID, true))
	require.NoError(t, curator.ProcessOne(ctx))
	require.Eventually(t, func() bool {
		return ts.DB.First(&draft, draft.ID).Error == nil && draft.ProcessStatus == "completed"
	}, 6*time.Second, 30*time.Millisecond)
	require.NoError(t, curator.ProcessOne(ctx))
	require.NoError(t, ts.DB.First(&item, ticketID).Error)
	require.Equal(t, model.TicketStatusResolved, item.Status)
	require.Contains(t, ask(), fmt.Sprintf("article_id=%d", draft.ID))

	// 推进调度时间，复查不应重复登记同一变化或直接覆盖已发布的文章。
	require.NotNil(t, item.TurboReadyAt)
	require.True(t, item.TurboReadyAt.After(time.Now()))
	require.Equal(t, draft.ProcessingVersion, item.TurboArticleVersion)
	due := func() {
		require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", ticketID).UpdateColumn("turbo_ready_at", time.Now().Add(-time.Minute)).Error)
	}
	var signal string
	var probes int
	probe := sourceProbe(func(ctx context.Context, url string) (string, adapter.FetchMeta, error) {
		probes++
		body, meta, err := (turboFetch{}).Fetch(ctx, url)
		switch signal {
		case "replace":
			switch url {
			case "https://docs.example.org/index":
				return "", meta, adapter.PageStatusError(410)
			case "https://archive.example.edu/check":
				return "独立核对指南：执行检索验收后核对索引覆盖率，并核实范围。", meta, nil
			}
		case "forged":
			body += "新增重要条件和例外条件"
		case "mixed", "removed", "withdrawn":
			if strings.Contains(url, "guide.example.net") {
				return "", meta, adapter.PageStatusError(http.StatusNotFound)
			}
			switch signal {
			case "mixed":
				body += "新增重要条件"
			case "removed":
				body = "新版已删除原有核验条款"
			case "withdrawn":
				return "", meta, adapter.PageStatusError(http.StatusGone)
			}
		case "changed":
			body += "新增重要条件"
		case "unavailable":
			return "", meta, adapter.PageStatusError(404)
		case "gone":
			return "", meta, adapter.PageStatusError(410)
		case "notice", "redirectNotice":
			if signal == "redirectNotice" {
				meta.FinalURL = "https://redirect.example.org/another"
			}
			return "本文已撤回。\n" + body, meta, nil
		case "superseded":
			require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where("id = ?", draft.ID).UpdateColumn("processing_version", draft.ProcessingVersion+1).Error)
			return "", meta, adapter.PageStatusError(410)
		}
		return "  " + body + "\n", meta, err
	})
	checker := turbo.NewResearcher(ts.DB, mode, tickets, kb, search, probe, nil)
	turbo.ConnectWorkers(discovery, checker, curator)
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	require.Zero(t, probes)
	due()
	require.NoError(t, mode.Set(ctx, ts.AdminID, false))
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	require.Zero(t, probes)
	require.NoError(t, mode.Set(ctx, ts.AdminID, true))
	var lastSignal string
	for _, state := range []string{"unchanged", "changed", "changed", "forged", "forged", "mixed", "removed", "removed", "withdrawn", "unavailable", "gone", "unchanged", "superseded"} {
		due()
		signal = state
		require.NoError(t, checker.CheckOneSourceSet(ctx))
		var checked model.Ticket
		require.NoError(t, ts.DB.First(&checked, ticketID).Error)
		require.Empty(t, checked.TurboClaim)
		if state == "changed" {
			var candidate struct {
				Content        string
				Sources        []turbo.ResearchSource
				ArticleVersion int64 `json:"article_version"`
			}
			require.NoError(t, json.Unmarshal(checked.TurboRevision, &candidate))
			require.Equal(t, draft.ProcessingVersion, candidate.ArticleVersion)
			require.Contains(t, candidate.Content, "新增重要条件")
			require.Len(t, candidate.Sources, 2)
			require.Contains(t, candidate.Sources[0].Body, "新增重要条件")
			require.NotContains(t, string(checked.TurboEvidence), "新增重要条件")
		} else {
			require.Empty(t, checked.TurboRevision)
		}
		if state == "superseded" {
			require.Nil(t, checked.TurboReadyAt)
			require.Equal(t, "unchanged", checked.TurboSourceState)
			continue
		}
		want := state
		if state == "forged" {
			want = "changed"
			require.Contains(t, checked.TurboRevisionResult, "引文无法逐项回查")
		}
		mixed := state == "mixed" || state == "removed" || state == "withdrawn"
		if mixed {
			want = "changed"
			if state == "withdrawn" {
				want = "gone"
				var record model.TicketRecord
				require.NoError(t, ts.DB.Where("ticket_id=? AND action=?", ticketID, "turbo_source_gone").Last(&record).Error)
				require.Contains(t, record.Content, "部分引文出现撤回信号的正文单元 [1]")
				require.NotContains(t, record.Content, "核对覆盖率")
			}
			var observations []struct {
				State   string
				Missing bool `json:"excerpt_missing"`
			}
			require.NoError(t, json.Unmarshal(checked.TurboSourceChecks, &observations))
			require.Len(t, observations, 2)
			require.Equal(t, want, observations[0].State)
			require.Equal(t, state == "removed", observations[0].Missing)
			require.Equal(t, "unavailable", observations[1].State)
		}
		require.Equal(t, want, checked.TurboSourceState)
		require.NotNil(t, checked.TurboSourceCheckedAt)
		require.NotNil(t, checked.TurboReadyAt)
		require.True(t, checked.TurboReadyAt.After(time.Now()))
		delay := checked.TurboReadyAt.Sub(*checked.TurboSourceCheckedAt)
		if state == "unavailable" || mixed || (state != lastSignal && (want == "changed" || want == "gone")) {
			require.Equal(t, 24*time.Hour, delay)
		} else {
			require.Equal(t, 7*24*time.Hour, delay)
		}
		lastSignal = state
	}
	var changes int64
	require.EqualValues(t, 4, revisionCalls.Load(), "两组新证据分别复核原稿和候选稿，重复观察不重试已确定的结果")
	require.NoError(t, ts.DB.Model(&model.TicketRecord{}).Where("ticket_id=? AND action=?", ticketID, "turbo_source_changed").Count(&changes).Error)
	require.EqualValues(t, 4, changes, "两版新增内容、第二页失效、原选段消失分别登记，重复观察不新增记录")
	var preserved model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&preserved, draft.ID).Error)
	require.Equal(t, draft.Content, preserved.Content)
	require.Equal(t, model.ArticleStatusPublished, preserved.Status)

	// 上一个用例只推进了处理版本，重新关联相同正文以验证修订发布事务。
	require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id=?", ticketID).UpdateColumn("turbo_article_version", preserved.ProcessingVersion).Error)
	due()
	signal = "changed"
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	readChunks := func() string {
		var parts []string
		require.NoError(t, ts.DB.Model(&model.KnowledgeChunk{}).Where("article_id=?", draft.ID).Order("chunk_index").Pluck("content", &parts).Error)
		require.NotEmpty(t, parts)
		return strings.Join(parts, "\n")
	}
	originalChunks := readChunks()
	const revisedTerm = "核对覆盖率时注意新增重要条件"
	before, err := ts.bm25.Retrieve(ctx, revisedTerm, kbID, 5)
	require.NoError(t, err)
	require.Empty(t, before)
	readFile := func(key string) string {
		key = strings.TrimPrefix(key, "cognik-documents/")
		file, err := ts.docStorage.DownloadFile(ctx, "cognik-documents", path.Dir(key), path.Base(key))
		require.NoError(t, err)
		defer file.Close()
		data, err := io.ReadAll(file)
		require.NoError(t, err)
		return string(data)
	}
	oldFile := readFile(preserved.MinioPath)
	require.NotContains(t, originalChunks, "新增重要条件")
	require.NoError(t, ts.DB.Exec("ALTER TABLE knowledge_articles ADD CONSTRAINT fixture_block_revision CHECK (content NOT LIKE '%新增重要条件%') NOT VALID").Error)
	defer ts.DB.Exec("ALTER TABLE knowledge_articles DROP CONSTRAINT IF EXISTS fixture_block_revision")
	require.ErrorContains(t, curator.PublishOneRevision(ctx), "fixture_block_revision")
	require.Equal(t, originalChunks, readChunks())
	var rollback model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&rollback, draft.ID).Error)
	require.Equal(t, preserved.Content, rollback.Content)
	require.Equal(t, preserved.MinioPath, rollback.MinioPath)
	require.Equal(t, oldFile, readFile(rollback.MinioPath))
	var versions int64
	require.NoError(t, ts.DB.Model(&model.ArticleRevision{}).Where("article_id=?", draft.ID).Count(&versions).Error)
	require.Zero(t, versions)
	expireRevision := func() {
		require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id=?", ticketID).UpdateColumn("turbo_revision_at", time.Now().Add(-time.Minute)).Error)
	}
	for range 2 {
		expireRevision()
		require.ErrorContains(t, curator.PublishOneRevision(ctx), "fixture_block_revision")
	}
	expireRevision()
	require.NoError(t, curator.PublishOneRevision(ctx))
	var deferred model.Ticket
	require.NoError(t, ts.DB.First(&deferred, ticketID).Error)
	require.Nil(t, deferred.TurboRevisionAt)
	require.NotEmpty(t, deferred.TurboRevision)
	require.Empty(t, deferred.TurboClaim)
	require.NoError(t, ts.DB.Exec("ALTER TABLE knowledge_articles DROP CONSTRAINT fixture_block_revision").Error)
	due()
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	require.NoError(t, curator.PublishOneRevision(ctx))
	require.NoError(t, curator.PublishOneRevision(ctx))
	var revised model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&revised, draft.ID).Error)
	require.Equal(t, preserved.ProcessingVersion+1, revised.ProcessingVersion)
	require.Contains(t, revised.Content, "新增重要条件")
	require.NotEqual(t, preserved.MinioPath, revised.MinioPath)
	require.Contains(t, readChunks(), "新增重要条件")
	require.Contains(t, readFile(revised.MinioPath), revisedTerm)
	t.Run("异常退出后的修订文件回收", func(t *testing.T) {
		const bucket = "cognik-documents"
		active := strings.TrimPrefix(revised.MinioPath, bucket+"/")
		base := fmt.Sprintf("kb-%d/published/article-%d", kbID, draft.ID)
		orphan := base + "-cb20fd64-d860-4f22-8e78-386bc4ab42c0.md"
		pending := base + "-cb20fd64-d860-4f22-8e78-386bc4ab42c1.md"
		ordinary := base + ".md"
		var jobs int64
		require.NoError(t, ts.DB.Model(&model.RevisionFileCleanup{}).Count(&jobs).Error)
		require.Zero(t, jobs)
		for _, key := range []string{orphan, pending, ordinary, active} {
			if key != active {
				require.NoError(t, ts.docStorage.UploadFile(ctx, bucket, path.Dir(key), path.Base(key), strings.NewReader("fixture"), 7, "text/markdown"))
			}
			ready := time.Now().Add(-time.Hour)
			if key == pending {
				ready = time.Now().Add(time.Hour)
			}
			require.NoError(t, ts.DB.Create(&model.RevisionFileCleanup{Path: key, ArticleID: draft.ID, KBID: kbID, ReadyAt: ready}).Error)
		}
		for i := 0; i < 4; i++ {
			found, err := kb.CleanupOneRevisionFile(ctx)
			require.NoError(t, err)
			require.Equal(t, i < 3, found)
		}
		_, err := ts.docStorage.DownloadFile(ctx, bucket, path.Dir(orphan), path.Base(orphan))
		require.Error(t, err)
		require.Contains(t, readFile(active), revisedTerm)
		require.Equal(t, "fixture", readFile(pending))
		require.Equal(t, "fixture", readFile(ordinary))
		require.NoError(t, ts.DB.Model(&model.RevisionFileCleanup{}).Count(&jobs).Error)
		require.EqualValues(t, 1, jobs)
	})
	after, err := ts.bm25.Retrieve(ctx, revisedTerm, kbID, 5)
	require.NoError(t, err)
	require.NotEmpty(t, after)
	require.Equal(t, revised.ID, after[0].ArticleID)
	var history model.ArticleRevision
	require.NoError(t, ts.DB.Where("article_id=? AND version=?", draft.ID, preserved.ProcessingVersion).First(&history).Error)
	require.Equal(t, preserved.Content, history.Content)
	require.NotContains(t, string(history.Evidence), "新增重要条件")
	var switched model.Ticket
	require.NoError(t, ts.DB.First(&switched, ticketID).Error)
	require.Empty(t, switched.TurboRevision)
	require.Equal(t, revised.ProcessingVersion, switched.TurboArticleVersion)
	require.Contains(t, string(switched.TurboEvidence), "新增重要条件")
	historyURL := fmt.Sprintf("/api/v1/admin/articles/%d/revisions", draft.ID)
	page := assertOK(t, ts.doAuth(t, http.MethodGet, historyURL, nil))["data"].(map[string]any)
	require.EqualValues(t, revised.ProcessingVersion, page["current_version"])
	require.NotContains(t, fmt.Sprint(page), "fixture-version")
	rows := page["entries"].([]any)
	require.Len(t, rows, 1)
	require.Equal(t, preserved.Content, rows[0].(map[string]any)["content"])
	restoreURL := fmt.Sprintf("%s/%d/restore", historyURL, preserved.ProcessingVersion)
	payload := map[string]any{"expected_version": revised.ProcessingVersion}
	assertForbidden(t, ts.doReporter(t, http.MethodPost, restoreURL, payload))
	assertOK(t, ts.doAuth(t, http.MethodPost, restoreURL, payload))
	assertConflict(t, ts.doAuth(t, http.MethodPost, restoreURL, payload))
	var restored model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&restored, draft.ID).Error)
	require.Equal(t, revised.ProcessingVersion+1, restored.ProcessingVersion)
	require.Equal(t, preserved.Content, restored.Content)
	require.NotContains(t, readFile(restored.MinioPath), "新增重要条件")
	require.Equal(t, originalChunks, readChunks())
	stale, err := ts.bm25.Retrieve(ctx, revisedTerm, kbID, 5)
	require.NoError(t, err)
	require.Empty(t, stale)
	var paused model.Ticket
	require.NoError(t, ts.DB.First(&paused, ticketID).Error)
	require.Nil(t, paused.TurboReadyAt)
	require.Equal(t, "restored", paused.TurboSourceState)
	require.JSONEq(t, string(history.Evidence), string(paused.TurboEvidence))
	page = assertOK(t, ts.doAuth(t, http.MethodGet, historyURL, nil))["data"].(map[string]any)
	require.Len(t, page["entries"], 2)
	require.Equal(t, revised.Content, page["entries"].([]any)[0].(map[string]any)["content"])
	older := assertOK(t, ts.doAuth(t, http.MethodGet, fmt.Sprintf("%s?before=%d", historyURL, revised.ProcessingVersion), nil))["data"].(map[string]any)
	require.Len(t, older["entries"], 1)
	require.Equal(t, preserved.Content, older["entries"].([]any)[0].(map[string]any)["content"])
	require.Equal(t, false, older["has_more"])
	var restoreAudits int64
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action=? AND target_id=? AND operator_id=?", "knowledge.restore", draft.ID, ts.AdminID).Count(&restoreAudits).Error)
	require.EqualValues(t, 1, restoreAudits)
	require.Equal(t, true, page["checks_paused"])
	restoredVersion := restored.ProcessingVersion
	assertOK(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/reindex", draft.ID), nil))
	require.Eventually(t, func() bool {
		return ts.DB.First(&restored, draft.ID).Error == nil && restored.ProcessStatus == "completed" && restored.ProcessingVersion > restoredVersion
	}, 6*time.Second, 30*time.Millisecond)
	page = assertOK(t, ts.doAuth(t, http.MethodGet, historyURL, nil))["data"].(map[string]any)
	require.Equal(t, true, page["checks_paused"])
	require.EqualValues(t, restored.ProcessingVersion, page["current_version"])
	resumeURL := fmt.Sprintf("%s/%d/resume-checks", historyURL, restored.ProcessingVersion)
	assertForbidden(t, ts.doReporter(t, http.MethodPost, resumeURL, nil))
	assertConflict(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("%s/%d/resume-checks", historyURL, revised.ProcessingVersion), nil))
	require.NoError(t, mode.Set(ctx, ts.AdminID, false))
	assertOK(t, ts.doAuth(t, http.MethodPost, resumeURL, nil))
	assertConflict(t, ts.doAuth(t, http.MethodPost, resumeURL, nil))
	page = assertOK(t, ts.doAuth(t, http.MethodGet, historyURL, nil))["data"].(map[string]any)
	require.Equal(t, false, page["checks_paused"])
	beforeResume := probes
	signal = "unchanged"
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	require.Equal(t, beforeResume, probes)
	require.NoError(t, mode.Set(ctx, ts.AdminID, true))
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	require.Equal(t, beforeResume+2, probes)
	var resumed model.Ticket
	require.NoError(t, ts.DB.First(&resumed, ticketID).Error)
	require.Equal(t, "unchanged", resumed.TurboSourceState)
	for _, tc := range []struct {
		question string
		days     int
	}{
		{"归档完整性校验的基本原理", 30},
		{"最新归档标准的基本原理", 1},
		{item.Description, 7},
	} {
		require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id=?", ticketID).UpdateColumn("description", tc.question).Error)
		due()
		require.NoError(t, checker.CheckOneSourceSet(ctx))
		var scheduled model.Ticket
		require.NoError(t, ts.DB.First(&scheduled, ticketID).Error)
		require.NotNil(t, scheduled.TurboReadyAt)
		require.NotNil(t, scheduled.TurboSourceCheckedAt)
		require.Equal(t, time.Duration(tc.days)*24*time.Hour, scheduled.TurboReadyAt.Sub(*scheduled.TurboSourceCheckedAt), tc.question)
	}
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action=? AND target_id=? AND operator_id=?", "knowledge.resume_checks", draft.ID, ts.AdminID).Count(&restoreAudits).Error)
	require.EqualValues(t, 1, restoreAudits)

	// 转载旧正文不能替代撤回来源。新来源须证明所有引文，发布前保留原证据。
	signal = "replace"
	due()
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	var insufficient model.Ticket
	require.NoError(t, ts.DB.First(&insufficient, ticketID).Error)
	require.Contains(t, insufficient.TurboRevisionResult, "独立替代来源不足")
	require.Empty(t, insufficient.TurboRevision)
	search.replacement.Store(true)
	forgeRevisedQuote.Store(true)
	due()
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	var rejected model.Ticket
	require.NoError(t, ts.DB.First(&rejected, ticketID).Error)
	require.Empty(t, rejected.TurboRevision)
	require.Contains(t, rejected.TurboRevisionResult, "引文")
	forgeRevisedQuote.Store(false)
	due()
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	var replacement model.Ticket
	require.NoError(t, ts.DB.First(&replacement, ticketID).Error)
	require.Contains(t, string(replacement.TurboRevision), "archive.example.edu")
	require.NotContains(t, string(replacement.TurboEvidence), "archive.example.edu")
	require.NoError(t, curator.PublishOneRevision(ctx))
	require.NoError(t, ts.DB.First(&restored, draft.ID).Error)
	require.Contains(t, restored.Content, "archive.example.edu")
	require.NotContains(t, restored.Content, "docs.example.org")
	var repaired model.Ticket
	require.NoError(t, ts.DB.First(&repaired, ticketID).Error)
	require.Contains(t, string(repaired.TurboEvidence), "archive.example.edu")
	require.Empty(t, repaired.TurboRevision)
	require.Equal(t, restored.ProcessingVersion, repaired.TurboArticleVersion)
	search.replacement.Store(false)

	// 单次撤回、部分失效和短时间重复探测均不应停用。跨日复核后再验证问答入口。
	ageCheck := func() {
		require.NoError(t, ts.DB.Exec("UPDATE tickets SET turbo_source_checked_at=now()-interval '25 hours' WHERE id=?", ticketID).Error)
	}
	for _, observation := range []string{"withdrawn", "withdrawn", "redirectNotice", "redirectNotice", withdrawalSignal, withdrawalSignal} {
		signal = observation
		due()
		require.NoError(t, checker.CheckOneSourceSet(ctx))
		require.NoError(t, ts.DB.First(&restored, draft.ID).Error)
		require.Equal(t, model.ArticleStatusPublished, restored.Status)
		if observation == "withdrawn" || observation == "redirectNotice" {
			ageCheck()
		}
	}
	require.Contains(t, ask(), fmt.Sprintf("article_id=%d", draft.ID))
	ageCheck()
	require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs ADD CONSTRAINT fixture_no_withdraw_audit CHECK (action <> 'ticket.turbo.source_withdrawn') NOT VALID").Error)
	defer func() {
		require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT IF EXISTS fixture_no_withdraw_audit").Error)
	}()
	due()
	require.Error(t, checker.CheckOneSourceSet(ctx))
	require.NoError(t, ts.DB.First(&restored, draft.ID).Error)
	require.Equal(t, model.ArticleStatusPublished, restored.Status)
	var pendingWithdrawal model.Ticket
	require.NoError(t, ts.DB.First(&pendingWithdrawal, ticketID).Error)
	require.Equal(t, "gone", pendingWithdrawal.TurboSourceState)
	require.NotNil(t, pendingWithdrawal.TurboReadyAt)
	require.Contains(t, ask(), fmt.Sprintf("article_id=%d", draft.ID))
	require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT fixture_no_withdraw_audit").Error)
	due()
	require.NoError(t, checker.CheckOneSourceSet(ctx))
	var withdrawn model.Ticket
	require.NoError(t, ts.DB.First(&withdrawn, ticketID).Error)
	require.Equal(t, "withdrawn", withdrawn.TurboSourceState)
	require.Contains(t, string(withdrawn.TurboSourceChecks), withdrawalSignal)
	require.Nil(t, withdrawn.TurboReadyAt)
	require.NoError(t, ts.DB.First(&restored, draft.ID).Error)
	require.Equal(t, model.ArticleStatusDisabled, restored.Status)
	require.NotContains(t, ask(), fmt.Sprintf("article_id=%d", draft.ID))
	var withdrawals int64
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action=? AND target_id=?", "ticket.turbo.source_withdrawn", ticketID).Count(&withdrawals).Error)
	require.EqualValues(t, 1, withdrawals)

	// 伪造引文、来源冲突及自相矛盾的隐私判定均须留待核查，复扫不能发布。
	for _, tc := range []struct{ title, question, reason string }{
		{"缺证示例", "如何验证另一项结论？", "改写稿引文无法逐项回查到来源原文"},
		{"冲突示例", "两份索引报告互相矛盾，覆盖率如何确定？", "来源之间存在未解决的冲突"},
		{"复核矛盾", "如何生成可公开的索引报告？", "包含不宜发布的信息"},
	} {
		var rejectedID int64
		require.NoError(t, ts.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var err error
			rejectedID, err = tickets.CreateTurboTicket(ctx, tx, ts.AdminID, kbID, tc.title, tc.question)
			return err
		}))
		forgeRevisedQuote.Store(tc.title == "缺证示例")
		require.NoError(t, worker.ProcessOne(ctx))
		require.NoError(t, curator.ProcessOne(ctx))
		require.NoError(t, curator.ProcessOne(ctx))
		var rejectedTicket model.Ticket
		require.NoError(t, ts.DB.First(&rejectedTicket, rejectedID).Error)
		require.Equal(t, model.TicketStatusProcessing, rejectedTicket.Status)
		require.Equal(t, "needs_attention", rejectedTicket.TurboReview)
		var rejectedArticle model.KnowledgeArticle
		require.NoError(t, ts.DB.First(&rejectedArticle, *rejectedTicket.RelatedArticleID).Error)
		require.Equal(t, model.ArticleStatusRejected, rejectedArticle.Status)
		var rejectedRecord model.TicketRecord
		require.NoError(t, ts.DB.Where("ticket_id = ? AND action = ?", rejectedID, "turbo_needs_attention").Take(&rejectedRecord).Error)
		require.Contains(t, rejectedRecord.Content, tc.reason)
		require.NotContains(t, rejectedRecord.Content, "抽查十条结果")

	}

	// 复核通过后变更问题，原稿不能继续自动发布或关闭新问题。
	forgeRevisedQuote.Store(false)
	var changedID int64
	require.NoError(t, ts.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		changedID, err = tickets.CreateTurboTicket(ctx, tx, ts.AdminID, kbID, "索引验证", "如何验证索引覆盖率？")
		return err
	}))
	require.NoError(t, worker.ProcessOne(ctx))
	require.NoError(t, curator.ProcessOne(ctx))
	var changed model.Ticket
	require.NoError(t, ts.DB.First(&changed, changedID).Error)
	require.Equal(t, "approved", changed.TurboReview)
	require.NoError(t, tickets.UpdateTicket(ctx, changedID, ts.AdminID, request.UpdateTicketRequest{Title: changed.Title, Tags: []string{"验证"}}))
	require.NoError(t, ts.DB.First(&changed, changedID).Error)
	require.Equal(t, "approved", changed.TurboReview)
	require.NoError(t, tickets.UpdateTicket(ctx, changedID, ts.AdminID, request.UpdateTicketRequest{Description: "如何检查文件编码？"}))
	require.NoError(t, curator.ProcessOne(ctx))
	require.NoError(t, ts.DB.First(&changed, changedID).Error)
	require.Equal(t, "needs_attention", changed.TurboReview)
	var kept model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&kept, *changed.RelatedArticleID).Error)
	require.Equal(t, model.ArticleStatusApproved, kept.Status)
	var count int64
	require.NoError(t, ts.DB.Model(&model.TicketRecord{}).Where("ticket_id=? AND action=?", changedID, "turbo_needs_attention").Count(&count).Error)
	require.EqualValues(t, 1, count)

}

// turboWorkerModel 为提单、调研和复核返回固定结果。
func turboWorkerModel(t *testing.T) func() *llm.ChatModel {
	t.Helper()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var input struct{ Messages []llm.Message }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Messages) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		prompt := input.Messages[0].Content
		reply := "## 验证方法\n使用检索验收核对索引覆盖率 [1]，再复核遗漏结果 [2]。"
		switch {
		case strings.Contains(prompt, "挑选可以复用的研究题目"):
			reply = `{"eligible":true,"title":"索引验证","question":"如何验证索引覆盖率？"}`
		case strings.Contains(prompt, "独立的知识文档复核员"):
			reply = `{"approved":true,"proofs":[{"block":1,"source":1,"quote":"执行检索验收后核对索引覆盖率"},{"block":1,"source":2,"quote":"抽查遗漏结果后记录未覆盖的条目"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
			map[string]any{"message": map[string]string{"content": reply}},
		}})
	}))
	t.Cleanup(provider.Close)
	client := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	return func() *llm.ChatModel { return client }
}

// askTurboIndex 每次使用新会话，避免读到上轮答案。
func askTurboIndex(t *testing.T, ts *apiTestServer) string {
	t.Helper()
	data := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
	path := fmt.Sprintf("%s/%d/stream", threadsPath, int64(data["id"].(float64)))
	_, events := ts.doSSE(t, path, map[string]string{"question": "对话检索验收"})
	require.Contains(t, string(events), `"type":"done"`)
	return string(events)
}

// TestAPI_TurboWorkersDrainQuestion 验证用户提问后后台任务可在首个轮询间隔内完成。
func TestAPI_TurboWorkersDrainQuestion(t *testing.T) {
	search := &turboSearch{started: make(chan struct{}), release: make(chan struct{})}
	close(search.release)
	getModel := turboWorkerModel(t)
	ts := startAPITestServerWithDiscovery(t, getModel)
	defer ts.close()
	kbID := ts.seedKB(t, "turbo-worker-wake")
	writer := audit.NewAuditService(audit.NewAuditRepo(ts.DB))
	mode := systemconfig.NewTurboMode(ts.DB, writer)
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(ts.DB), writer, runtime.NewGormTxManager(ts.DB), nil, nil, nil)
	kb := ts.knowledgeSvc
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	// 对话入口与后台扫描共用线索发现器，和生产入口一致。
	research := turbo.NewResearcher(ts.DB, mode, tickets, kb, search, turboFetch{}, getModel)
	curator := turbo.NewCurator(ts.DB, mode, tickets, kb, getModel)
	turbo.ConnectWorkers(ts.discovery, research, curator)
	workers.Go(func() { ts.discovery.Run(ctx) })
	workers.Go(func() { research.Run(ctx) })
	workers.Go(func() { curator.Run(ctx) })

	assertOK(t, ts.doAuth(t, http.MethodPut, "/api/v1/admin/configs/turbo", map[string]bool{"enabled": true}))
	started := time.Now()
	askTurboIndex(t, ts)
	var resolved model.Ticket
	require.Eventually(t, func() bool {
		return ts.DB.WithContext(ctx).Where("source = ? AND related_kb_id = ? AND status = ?",
			model.TicketSourceTurbo, kbID, model.TicketStatusResolved).Find(&resolved).RowsAffected == 1
	}, 8*time.Second, 50*time.Millisecond, "首个轮询间隔内未完成提单、调研、复核和入库")
	t.Logf("从提问到工单解决耗时 %s", time.Since(started).Round(time.Millisecond))
	require.Equal(t, "indexed", resolved.TurboReview)
	require.NotNil(t, resolved.RelatedArticleID)
	var article model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&article, *resolved.RelatedArticleID).Error)
	require.Equal(t, model.ArticleStatusPublished, article.Status)
	require.Equal(t, "completed", article.ProcessStatus)
	require.Contains(t, askTurboIndex(t, ts), fmt.Sprintf("article_id=%d", article.ID))
}

func TestAPI_TurboDiscoveryFromRetrievalGap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "turbo-discovery")
	require.EqualValues(t, 1, kbID)
	ask := func() {
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		path := fmt.Sprintf("%s/%d/stream", threadsPath, int64(thread["id"].(float64)))
		_, events := ts.doSSE(t, path, map[string]string{"question": "对话检索验收"})
		require.Contains(t, string(events), `"type":"done"`)
	}
	ask()
	var gapCount int64
	require.NoError(t, ts.DB.Model(&model.TurboGap{}).Count(&gapCount).Error)
	require.Zero(t, gapCount)
	setMode := func(enabled bool) {
		assertOK(t, ts.doAuth(t, http.MethodPut, "/api/v1/admin/configs/turbo", map[string]bool{"enabled": enabled}))
	}
	setMode(true)
	ask()
	ask()
	require.NoError(t, ts.DB.Model(&model.TurboGap{}).Count(&gapCount).Error)
	require.EqualValues(t, 1, gapCount)

	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	var modelCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if modelCalls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
			map[string]any{"message": map[string]string{"content": `{"eligible":true,"title":"索引指南","question":"如何验证知识索引的覆盖质量？"}`}},
		}})
	}))
	defer provider.Close()
	defer releaseOnce.Do(func() { close(release) })
	client := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	newWorker := func(db *gorm.DB) *turbo.Discovery {
		auditSvc := audit.NewAuditService(audit.NewAuditRepo(db))
		mode := systemconfig.NewTurboMode(db, auditSvc)
		tickets := ticket.NewTicketService(ticket.NewTicketRepo(db), auditSvc, runtime.NewGormTxManager(db), nil, nil, nil)
		return turbo.NewDiscovery(db, mode, tickets, func() *llm.ChatModel { return client })
	}
	peerDB, err := database.Init(apiDatabaseConfig())
	require.NoError(t, err)
	pool, err := peerDB.DB()
	require.NoError(t, err)
	defer pool.Close()
	worker, peer := newWorker(ts.DB), newWorker(peerDB)
	require.NoError(t, worker.RecordGap(ctx, ts.AdminID, kbID, "这个测试标记 sk-syntheticFixture123 是否应写进文档"))
	require.NoError(t, ts.DB.Model(&model.TurboGap{}).Count(&gapCount).Error)
	require.EqualValues(t, 1, gapCount)
	finished := make(chan error, 1)
	go func() { finished <- worker.ProcessOne(ctx) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("没有领取到真实对话产生的缺口")
	}
	require.NoError(t, peer.ProcessOne(ctx))
	require.EqualValues(t, 1, modelCalls.Load())
	setMode(false)
	releaseOnce.Do(func() { close(release) })
	require.NoError(t, <-finished)
	var ticketCount int64
	require.NoError(t, ts.DB.Model(&model.Ticket{}).Count(&ticketCount).Error)
	require.Zero(t, ticketCount)

	// 模拟上一个领取租约到期，恢复后由另一个实例继续处理。
	require.NoError(t, ts.DB.Model(&model.TurboGap{}).Where("kb_id = ?", kbID).Update("ready_at", time.Now().Add(-time.Minute)).Error)
	setMode(true)
	require.NoError(t, peer.ProcessOne(ctx))
	require.NoError(t, worker.ProcessOne(ctx))
	require.EqualValues(t, 2, modelCalls.Load())
	var item model.Ticket
	require.NoError(t, ts.DB.Take(&item).Error)
	require.Equal(t, model.TicketSourceTurbo, item.Source)
	require.Equal(t, model.TicketStatusPending, item.Status)
	require.Equal(t, kbID, *item.RelatedKBID)
	require.Equal(t, "索引指南", item.Title)
	require.Equal(t, "如何验证知识索引的覆盖质量？", item.Description)
	var gap model.TurboGap
	require.NoError(t, ts.DB.Take(&gap).Error)
	require.Equal(t, "proposed", gap.Status)
	require.Equal(t, item.ID, *gap.TicketID)
	require.Empty(t, gap.Query)
	var trace model.TicketRecord
	require.NoError(t, ts.DB.Where("ticket_id = ?", item.ID).Take(&trace).Error)
	require.Equal(t, "auto_created", trace.Action)
	require.Zero(t, trace.OperatorID)
	var auditCount int64
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action = ? AND target_id = ?", "ticket.turbo.propose", item.ID).Count(&auditCount).Error)
	require.EqualValues(t, 1, auditCount)
}

// TestAPI_TurboQuestionAdmission 验证门户检索缺口的准入、去重和缺证转人工。
func TestAPI_TurboQuestionAdmission(t *testing.T) {
	var discoveryCalls atomic.Int32
	var unexpectedCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var input struct{ Messages []llm.Message }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Messages) != 2 {
			http.Error(w, "无效测试请求", http.StatusBadRequest)
			return
		}
		var reply string
		switch input.Messages[1].Content {
		case turboPersonalQuestion:
			reply = `{"eligible":false}`
		case turboEvidenceQuestion:
			reply = `{"eligible":true,"title":"目录归档验收","question":"如何为仍在运行的公开资料目录核对归档完整性？"}`
		default:
			unexpectedCalls.Add(1)
			http.Error(w, "非预期样本进入模型", http.StatusBadRequest)
			return
		}
		discoveryCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
			map[string]any{"message": map[string]string{"content": reply}},
		}})
	}))
	defer provider.Close()
	client := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})
	getModel := func() *llm.ChatModel { return client }
	ts := startAPITestServerWithDiscovery(t, getModel)
	defer ts.close()
	require.EqualValues(t, 1, ts.seedKB(t, "turbo-admission"))
	assertOK(t, ts.doAuth(t, http.MethodPut, "/api/v1/admin/configs/turbo", map[string]bool{"enabled": true}))

	ctx := t.Context()
	for _, question := range []string{turboPrivateQuestion, "仅查知识库，如何核对归档？", "我们部门的归档流程是什么？", "我的报销单谁审批？", turboPersonalQuestion, turboEvidenceQuestion, turboEvidenceQuestion} {
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		path := fmt.Sprintf("%s/%d/stream", threadsPath, int64(thread["id"].(float64)))
		ask := func(query string) {
			t.Helper()
			_, events := ts.doSSE(t, path, map[string]string{"question": query})
			require.Contains(t, string(events), `"type":"tool_result"`, query)
			require.Contains(t, string(events), `"type":"done"`)
		}
		ask(question)
		if question == "我的报销单谁审批？" {
			ask("需要哪些材料？")
		}
	}
	var queued []model.TurboGap
	require.NoError(t, ts.DB.Session(&gorm.Session{Logger: ts.DB.Logger.LogMode(logger.Silent)}).
		Order("id").Find(&queued).Error)
	require.Len(t, queued, 2, "私有地址、内部流程和仅查库问题不入队，重复检索只入队一次")
	require.Equal(t, turboPersonalQuestion, queued[0].Query)
	require.Equal(t, turboEvidenceQuestion, queued[1].Query)

	// 模拟升级前已入队的私有地址，消费时应清理原文且不调用模型。
	require.NoError(t, ts.discovery.RecordGap(ctx, queued[0].UserID, queued[0].KBID, "如何核对旧服务的访问地址？"))
	require.NoError(t, ts.DB.Model(&model.TurboGap{}).Where("id > ?", queued[1].ID).
		Update("query", "旧服务地址 http://[fd00::12]:8080").Error)
	for range 3 {
		require.NoError(t, ts.discovery.ProcessOne(ctx))
	}
	require.NoError(t, ts.DB.Order("id").Find(&queued).Error)
	require.Len(t, queued, 3)
	require.Equal(t, "skipped", queued[2].Status)
	require.Nil(t, queued[2].TicketID)
	require.Empty(t, queued[2].Query)
	require.Equal(t, "skipped", queued[0].Status)
	require.Nil(t, queued[0].TicketID)
	require.Equal(t, "proposed", queued[1].Status)
	require.NotNil(t, queued[1].TicketID)
	require.Empty(t, queued[0].Query)
	require.Empty(t, queued[1].Query)
	require.EqualValues(t, 2, discoveryCalls.Load())

	writer := audit.NewAuditService(audit.NewAuditRepo(ts.DB))
	mode := systemconfig.NewTurboMode(ts.DB, writer)
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(ts.DB), writer, runtime.NewGormTxManager(ts.DB), nil, nil, nil)
	search := &interruptedTurboSearch{}
	worker := turbo.NewResearcher(ts.DB, mode, tickets, ts.knowledgeSvc, search, turboFetch{}, getModel)
	for attempt := 1; attempt <= 3; attempt++ {
		require.NoError(t, worker.ProcessOne(ctx))
		if attempt < 3 {
			require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", *queued[1].TicketID).
				Update("turbo_ready_at", time.Now().Add(-time.Minute)).Error)
		}
	}
	var items []model.Ticket
	require.NoError(t, ts.DB.Find(&items).Error)
	require.Len(t, items, 1)
	require.Equal(t, *queued[1].TicketID, items[0].ID)
	require.Equal(t, model.TicketStatusPending, items[0].Status)
	require.Equal(t, "needs_attention", items[0].TurboReview)
	require.Equal(t, 3, items[0].TurboAttempts)
	require.Nil(t, items[0].RelatedArticleID)
	var articleCount int64
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Count(&articleCount).Error)
	require.Zero(t, articleCount)
	require.EqualValues(t, 6, search.calls.Load())
	require.Zero(t, unexpectedCalls.Load())
}
