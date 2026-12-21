//go:build integration

package integration_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/tools"
	"cognik/internal/domain/knowledge"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/model"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const threadsPath = "/api/v1/portal/threads"

func TestAPI_ChatUsesLiveKnowledgeCatalog(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "新建运维知识库")
	ask := func() string {
		thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
		path := fmt.Sprintf("%s/%d/stream", threadsPath, int64(thread["id"].(float64)))
		_, events := ts.doSSE(t, path, map[string]string{"question": "知识库目录验收"})
		require.Contains(t, string(events), `"type":"done"`)
		return string(events)
	}
	require.Contains(t, ask(), "新建运维知识库")
	assertOK(t, ts.doAuth(t, http.MethodPut, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d", kbID), map[string]string{"name": "更名运维知识库"}))
	events := ask()
	require.Contains(t, events, "更名运维知识库")
	require.NotContains(t, events, "新建运维知识库")
}

// TestAPI_ChatThreadLifecycle 使用真实 API 路由、SQLite 和本地模型替身验证会话全流程。
func TestAPI_ChatThreadLifecycle(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	created := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))
	thread := created["data"].(map[string]any)
	require.Equal(t, "新对话", thread["title"])
	path := fmt.Sprintf("%s/%d", threadsPath, int64(thread["id"].(float64)))

	list := assertOK(t, ts.doAuth(t, http.MethodGet, threadsPath, nil))
	require.Len(t, list["data"], 1)
	assertBadRequest(t, ts.doAuth(t, http.MethodPost, path+"/stream", map[string]string{}))

	resp, body := ts.doSSE(t, path+"/stream", map[string]string{"question": "第一轮提问"})
	require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
	require.Contains(t, string(body), "本地测试回复")
	require.Contains(t, string(body), `"type":"done"`)

	detail := assertOK(t, ts.doAuth(t, http.MethodGet, path, nil))["data"].(map[string]any)
	require.Equal(t, "第一轮提问", detail["title"])
	require.Equal(t, map[string]any{
		"calls": float64(1), "reported_calls": float64(1),
		"input_tokens": float64(28), "output_tokens": float64(5),
		"cache_reported_calls": float64(1), "cached_input_tokens": float64(16), "uncached_input_tokens": float64(12),
	}, detail["model_usage"])
	msgs := detail["messages"].([]any)
	require.Len(t, msgs, 2)
	reply := msgs[1].(map[string]any)
	require.Equal(t, "completed", reply["status"])
	require.Greater(t, reply["last_seq"].(float64), float64(0))
	recovery := fmt.Sprintf("%s/stream?message_id=%d", path, int64(reply["id"].(float64)))
	replayed := ts.doAuth(t, http.MethodGet, recovery, nil)
	require.Equal(t, http.StatusOK, replayed.StatusCode)
	stream, err := io.ReadAll(replayed.Body)
	require.NoError(t, err)
	require.NoError(t, replayed.Body.Close())
	require.Contains(t, string(stream), `"type":"snapshot"`)
	require.Contains(t, string(stream), "本地测试回复")
	require.NotContains(t, string(stream), `"type":"token"`)
	assertNotFound(t, ts.doReporter(t, http.MethodGet, recovery, nil))
	delta := ts.doAuth(t, http.MethodGet, path+"/stream?since=0", nil)
	require.Equal(t, http.StatusOK, delta.StatusCode)
	payload, err := io.ReadAll(delta.Body)
	require.NoError(t, err)
	require.NoError(t, delta.Body.Close())
	require.Contains(t, string(payload), `"type":"token"`)

	assertNotFound(t, ts.doReporter(t, http.MethodGet, path, nil))
	assertNotFound(t, ts.doReporter(t, http.MethodDelete, path, nil))
	after := assertOK(t, ts.doAuth(t, http.MethodGet, path, nil))["data"].(map[string]any)
	require.Len(t, after["messages"], 2)

	assertOK(t, ts.doAuth(t, http.MethodPatch, path, map[string]string{"title": "改名后的会话"}))
	assertOK(t, ts.doAuth(t, http.MethodDelete, path, nil))
	assertNotFound(t, ts.doAuth(t, http.MethodGet, path, nil))
}

// TestAPI_ChatToolAuditPage 验证工具轨迹的状态、分页、所有者限制和脱敏边界。
func TestAPI_ChatToolAuditPage(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
	threadPath := fmt.Sprintf("%s/%d", threadsPath, int64(thread["id"].(float64)))
	_, events := ts.doSSE(t, threadPath+"/stream", map[string]string{"question": "工具脱敏验收"})
	require.Contains(t, string(events), `"type":"done"`)
	tracePath := threadPath + "/tool-calls"
	assertNotFound(t, ts.doReporter(t, http.MethodGet, tracePath, nil))
	assertBadRequest(t, ts.doAuth(t, http.MethodGet, tracePath+"?limit=101", nil))
	first := assertOK(t, ts.doAuth(t, http.MethodGet, tracePath+"?limit=1", nil))["data"].(map[string]any)
	items := first["items"].([]any)
	require.Len(t, items, 1)
	call := items[0].(map[string]any)
	require.Equal(t, "memory", call["tool"])
	require.Equal(t, "succeeded", call["status"])
	require.NotEmpty(t, call["finished_at"])
	require.NotEmpty(t, call["invocation_id"])
	require.Equal(t, call["id"], first["next_after_id"])
	next := assertOK(t, ts.doAuth(t, http.MethodGet, fmt.Sprintf("%s?after_id=%d", tracePath, int64(call["id"].(float64))), nil))["data"].(map[string]any)
	items = next["items"].([]any)
	require.Len(t, items, 2)
	require.Equal(t, "unknown", items[0].(map[string]any)["tool"])
	require.Equal(t, "rejected", items[0].(map[string]any)["status"])
	require.Equal(t, "failed", items[1].(map[string]any)["status"])
	require.Nil(t, next["next_after_id"])
	serialized := fmt.Sprint(first, next)
	for _, private := range []string{"fixture-private", "model-owned-id", "key is required"} {
		require.NotContains(t, serialized, private)
	}
	assertOK(t, ts.doAuth(t, http.MethodDelete, threadPath, nil))
	assertNotFound(t, ts.doAuth(t, http.MethodGet, tracePath, nil))
}

// TestAPI_AgentDraftReceiptTransaction 验证写入凭证失败回滚，重试可安全并发。
func TestAPI_AgentDraftReceiptTransaction(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "receipt-transaction")
	newService := func() *knowledge.KnowledgeService {
		return knowledge.NewKnowledgeService(knowledge.NewKnowledgeRepo(ts.DB),
			knowledge.WithEmbeddingDimension(1536), knowledge.WithDefaultEmbeddingModel("bge-m3"))
	}
	req := request.CreateArticleRequest{KBID: kbID, Title: "并发草稿", Content: "写入测试", ArticleType: "note"}
	turnID, operationID := uuid.NewString(), strings.Repeat("a", 64)
	t.Run("凭证失败时回滚草稿", func(t *testing.T) {
		require.NoError(t, ts.DB.Exec("ALTER TABLE agent_draft_receipts ADD CONSTRAINT test_receipt_update CHECK (article_id = 0)").Error)
		defer func() {
			require.NoError(t, ts.DB.Exec("ALTER TABLE agent_draft_receipts DROP CONSTRAINT test_receipt_update").Error)
		}()
		_, err := newService().CreateAgentDraft(t.Context(), req, ts.AdminID, turnID, operationID)
		require.Error(t, err)
		var articles, receipts int64
		require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where("kb_id = ?", kbID).Count(&articles).Error)
		require.NoError(t, ts.DB.Model(&model.AgentDraftReceipt{}).Count(&receipts).Error)
		require.Zero(t, articles)
		require.Zero(t, receipts)
	})

	type result struct {
		article *model.KnowledgeArticle
		err     error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			article, err := newService().CreateAgentDraft(t.Context(), req, ts.AdminID, turnID, operationID)
			results <- result{article, err}
		}()
	}
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.Equal(t, first.article.ID, second.article.ID)
	var count int64
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where("kb_id = ?", kbID).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

// TestAPI_AgentDraftReceipt 验证同轮同内容的重复调用复用真实 PostgreSQL 草稿。
func TestAPI_AgentDraftReceipt(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "agent-draft-receipt")
	require.EqualValues(t, 1, kbID)
	thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))["data"].(map[string]any)
	path := fmt.Sprintf("%s/%d/stream", threadsPath, int64(thread["id"].(float64)))
	_, events := ts.doSSE(t, path, map[string]string{"question": "草稿防重验收"})
	require.Contains(t, string(events), `"type":"done"`)
	require.Contains(t, string(events), "draft_1")
	require.Contains(t, string(events), "draft_2")

	var receipts []model.AgentDraftReceipt
	require.NoError(t, ts.DB.Find(&receipts).Error)
	require.Len(t, receipts, 1)
	receipt := receipts[0]
	require.Equal(t, ts.AdminID, receipt.CreatedBy)
	require.NotEmpty(t, receipt.TurnID)
	require.Equal(t, 2, strings.Count(string(events), fmt.Sprintf("article_id: %d", receipt.ArticleID)))
	var rows []model.KnowledgeArticle
	require.NoError(t, ts.DB.Where("kb_id = ?", kbID).Find(&rows).Error)
	require.Len(t, rows, 1)
	require.EqualValues(t, model.ArticleStatusDraft, rows[0].Status)
	require.Equal(t, receipt.ArticleID, rows[0].ID)
	require.NotEmpty(t, rows[0].MinioPath)

	// 新服务实例只依赖数据库凭证。删稿后重试不能复活旧草稿。
	newService := knowledge.NewKnowledgeService(knowledge.NewKnowledgeRepo(ts.DB),
		knowledge.WithEmbeddingDimension(1536), knowledge.WithDefaultEmbeddingModel("bge-m3"))
	req := request.CreateArticleRequest{KBID: kbID, Title: "草稿防重", Content: "验收文本", ArticleType: "note"}
	saved, err := newService.CreateAgentDraft(t.Context(), req, ts.AdminID, receipt.TurnID, receipt.OperationID)
	require.NoError(t, err)
	require.Equal(t, receipt.ArticleID, saved.ID)
	assertOK(t, ts.doAuth(t, http.MethodDelete, fmt.Sprintf("/api/v1/admin/articles/%d", saved.ID), nil))
	kbTool := tools.NewKBTool(tools.NewKBStoreImpl(nil, nil, nil, newService, 0, nil))
	args := `{"action":"create","kb_id":1,"title":"草稿防重","content":"验收文本","type":"note"}`
	originalCtx := agent.WithTurnID(agent.WithUserID(t.Context(), ts.AdminID), receipt.TurnID)
	result, committed, err := kbTool.ReadCommittedResult(originalCtx, args)
	require.NoError(t, err)
	require.True(t, committed)
	require.Contains(t, result, fmt.Sprintf("article_id: %d", receipt.ArticleID))
	_, committed, err = kbTool.ReadCommittedResult(agent.WithUserID(originalCtx, ts.AdminID+1), args)
	require.NoError(t, err)
	require.False(t, committed)
	_, err = newService.CreateAgentDraft(t.Context(), req, ts.AdminID, receipt.TurnID, receipt.OperationID)
	require.ErrorContains(t, err, "原草稿已删除")
	require.NoError(t, ts.DB.Find(&rows).Error)
	require.Empty(t, rows)
}

// TestAPI_ChatFeedbackAndRetrievalStats 验证反馈归属、覆盖语义与看板真实数据来源。
func TestAPI_ChatFeedbackAndRetrievalStats(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	const statsPath = "/api/v1/admin/dashboard/stats"
	stats := func() map[string]any {
		return assertOK(t, ts.doAuth(t, http.MethodGet, statsPath, nil))["data"].(map[string]any)
	}
	created := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]string{}))
	path := fmt.Sprintf("%s/%d", threadsPath, int64(created["data"].(map[string]any)["id"].(float64)))
	messages := func() []any {
		return assertOK(t, ts.doAuth(t, http.MethodGet, path, nil))["data"].(map[string]any)["messages"].([]any)
	}
	feedbackPath := func(message map[string]any) string {
		return fmt.Sprintf("%s/messages/%d/feedback", path, int64(message["id"].(float64)))
	}
	_, body := ts.doSSE(t, path+"/stream", map[string]string{"question": "无需检索的问题"})
	require.Contains(t, string(body), `"type":"done"`)
	require.Nil(t, stats()["avg_confidence"])
	msgs := messages()
	target := feedbackPath(msgs[1].(map[string]any))
	assertBadRequest(t, ts.doAuth(t, http.MethodPut, target, map[string]int{}))
	assertBadRequest(t, ts.doAuth(t, http.MethodPut, target, map[string]int{"feedback": 3}))
	assertNotFound(t, ts.doAuth(t, http.MethodPut, feedbackPath(msgs[0].(map[string]any)), map[string]int{"feedback": 1}))
	assertNotFound(t, ts.doReporter(t, http.MethodPut, target, map[string]int{"feedback": 1}))
	for range 2 {
		assertOK(t, ts.doAuth(t, http.MethodPut, target, map[string]int{"feedback": 1}))
	}
	require.Equal(t, float64(1), messages()[1].(map[string]any)["feedback"])
	require.Equal(t, float64(1), stats()["helpful_feedback"])
	history := model.ChatSession{UserID: ts.AdminID, Question: "历史问题"}
	require.NoError(t, ts.DB.Create(&history).Error)
	require.NoError(t, ts.DB.Create([]model.ChatMessage{
		{SessionID: history.ID, Role: "assistant", Content: "历史回复", Feedback: 1},
		{SessionID: history.ID, Role: "user", Content: "历史问题", Feedback: 1},
	}).Error)
	assertOK(t, ts.doAuth(t, http.MethodPut, target, map[string]int{"feedback": 2}))
	got := stats()
	require.Equal(t, float64(1), got["helpful_feedback"])
	require.Equal(t, float64(1), got["unhelpful_feedback"])
	assertOK(t, ts.doAuth(t, http.MethodPut, target, map[string]int{"feedback": 0}))
	require.Equal(t, float64(0), stats()["unhelpful_feedback"])

	kbID := ts.seedKB(t, "chat-retrieval-stats")
	require.EqualValues(t, 1, kbID)
	articleID := ts.seedArticle(t, kbID, "检索验收", "检索验收知识库内容")
	article := fmt.Sprintf("/api/v1/admin/articles/%d", articleID)
	assertOK(t, ts.doAuth(t, http.MethodPost, article+"/submit-review", nil))
	assertOK(t, ts.doOperator(t, http.MethodPost, article+"/review", map[string]bool{"approved": true}))
	assertOK(t, ts.doAuth(t, http.MethodPost, article+"/publish", nil))
	require.Eventually(t, func() bool {
		var count int64
		return ts.DB.Raw("SELECT count(*) FROM knowledge_articles WHERE id = ? AND process_status = 'completed'", articleID).
			Scan(&count).Error == nil && count == 1
	}, 5*time.Second, 50*time.Millisecond)
	_, body = ts.doSSE(t, path+"/stream", map[string]string{"question": "对话检索验收"})
	require.Contains(t, string(body), `"type":"done"`)
	require.NotContains(t, string(body), `"type":"retrieval_confidence"`)
	msgs = messages()
	require.Len(t, msgs, 4)
	confidence, ok := msgs[3].(map[string]any)["retrieval_confidence"].(float64)
	require.True(t, ok, "检索分数应保存在已完成回复中")
	require.Equal(t, 0.85, confidence)
	require.InDelta(t, confidence, stats()["avg_confidence"], 1e-9)

	_, body = ts.doSSE(t, path+"/stream", map[string]string{"question": "对话检索降级验收"})
	require.Contains(t, string(body), `"type":"done"`)
	msgs = messages()
	require.Len(t, msgs, 6)
	fallback := msgs[5].(map[string]any)
	require.Contains(t, fmt.Sprint(fallback["parts"]), "[sufficiency: ambiguous]")
	require.Contains(t, fmt.Sprint(fallback["parts"]), "检索验收知识库内容")
	require.NotContains(t, fallback, "retrieval_confidence")
	require.InDelta(t, confidence, stats()["avg_confidence"], 1e-9)
}
