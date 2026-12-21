//go:build integration

// api_knowledge_test.go — 知识库管理接口集成测试（knowledge.md 全覆盖）。
//
// 测试端点：
//
//	知识库: CRUD + 门户列表
//	文章:   CRUD + 状态筛选
//	审核:   submit-review / review (approve+reject)
//	发布:   publish / disable / enable
//	文档:   upload / status / retry
package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/agent/tools"
	"cognik/internal/domain/knowledge"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/database"
	"cognik/internal/infra/storage"
	"cognik/internal/parser"
	"cognik/internal/rag"
	"cognik/internal/shared/model"
	"cognik/test/shared/dbutil"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// BenchmarkKBToolReads 对比管理端全量读取路径与 Agent 的专用查询。
func BenchmarkKBToolReads(b *testing.B) {
	db := dbutil.Open(b).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	repo := knowledge.NewKnowledgeRepo(db)
	kb := model.KnowledgeBase{Name: "工具读取基准", RAGWorkspaceSlug: uuid.NewString()}
	require.NoError(b, db.Create(&kb).Error)
	b.Cleanup(func() { require.NoError(b, repo.DeleteKB(context.Background(), kb.ID)) })
	articles := make([]model.KnowledgeArticle, 1_000)
	for i := range articles {
		articles[i] = model.KnowledgeArticle{KBID: kb.ID, Title: fmt.Sprintf("部署手册 %d", i+1),
			Content: strings.Repeat("先核对部署环境，再备份正文、附件和索引。", 200),
			Status:  model.ArticleStatusPublished, ArticleType: "guide", Tags: []byte(`["部署"]`)}
	}
	require.NoError(b, db.CreateInBatches(&articles, 50).Error)
	svc := knowledge.NewKnowledgeService(repo)
	store := tools.NewKBStoreImpl(nil, nil, nil, svc, 0, nil)
	ids := make([]int64, 8)
	for i := range ids {
		ids[i] = articles[i].ID
	}
	b.Run("CatalogFull", func(b *testing.B) {
		for range b.N {
			result, err := svc.ListArticles(b.Context(), kb.ID, int(model.ArticleStatusPublished), 0, "", "", 1, 10_000)
			require.NoError(b, err)
			require.Len(b, result.Articles, 1_000)
		}
	})
	b.Run("CatalogPage", func(b *testing.B) {
		for range b.N {
			result, total, err := store.List(b.Context(), kb.ID, tools.KBFilter{Type: "guide", Tags: []string{"部署"}}, 20, 0)
			require.NoError(b, err)
			require.Len(b, result, 20)
			require.Equal(b, 1_000, total)
		}
	})
	b.Run("BodiesSerial", func(b *testing.B) {
		for range b.N {
			for _, id := range ids {
				article, err := svc.GetArticleDetail(b.Context(), id)
				require.NoError(b, err)
				require.Equal(b, id, article.ID)
			}
		}
	})
	b.Run("BodiesBatch", func(b *testing.B) {
		for range b.N {
			result, err := store.GetBatch(b.Context(), kb.ID, ids, 500)
			require.NoError(b, err)
			require.Len(b, result, len(ids))
		}
	})
}

// 验证工具目录分页、标签筛选与批量摘要的范围和顺序。
func TestAPI_KBToolCatalogAndBodies(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "tool-catalog")
	otherKB := ts.seedKB(t, "tool-catalog-other")
	published := model.ArticleStatusPublished
	articles := []model.KnowledgeArticle{
		{KBID: kbID, Title: "历史指南", Content: "知🙂识库", Status: published, Tags: []byte(`["部署"]`)},
		{KBID: kbID, Title: "新指南", Content: "摘要", Status: published, ArticleType: "guide", Tags: []byte(`["索引"]`)},
		{KBID: kbID, Title: "参考", Content: "参考正文", Status: published, ArticleType: "reference", Tags: []byte(`["部署"]`)},
		{KBID: kbID, Title: "草稿", Content: "草稿正文", Status: model.ArticleStatusDraft, Tags: []byte(`["部署"]`)},
		{KBID: otherKB, Title: "其他库", Content: "其他库正文", Status: published, Tags: []byte(`["部署"]`)},
	}
	require.NoError(t, ts.DB.Create(&articles).Error)
	store := tools.NewKBStoreImpl(nil, nil, nil, ts.knowledgeSvc, 0, nil)
	filter := tools.KBFilter{Type: "guide", Tags: []string{"部署", "索引"}}
	page, total, err := store.List(t.Context(), kbID, filter, 1, 0)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, page, 1)
	require.Equal(t, articles[1].ID, page[0].ArticleID)
	page, total, err = store.List(t.Context(), kbID, filter, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, page, 1)
	require.Equal(t, articles[0].ID, page[0].ArticleID)
	require.Equal(t, "guide", page[0].Type)
	page, total, err = store.List(t.Context(), kbID, filter, 1, 2)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Empty(t, page)

	readIDs := []int64{articles[1].ID, articles[3].ID, articles[0].ID, articles[4].ID, articles[0].ID}
	bodies, err := store.GetBatch(t.Context(), kbID, readIDs, 2)
	require.NoError(t, err)
	require.Len(t, bodies, 3)
	require.Equal(t, "摘要", bodies[0].Content)
	require.Equal(t, "知🙂\n...", bodies[1].Content)
	require.Equal(t, bodies[1], bodies[2])
	full, err := store.Get(t.Context(), kbID, articles[0].ID)
	require.NoError(t, err)
	require.Equal(t, articles[0].Content, full.Content)
}

// TestAPI_ArticleAssetDownload 验证同源附件下载、权限、范围请求和缓存校验。
func TestAPI_ArticleAssetDownload(t *testing.T) {
	ts := startAPIWithAI(t, liveChatAI(t))
	defer ts.close()

	var upload bytes.Buffer
	writer := multipart.NewWriter(&upload)
	part, err := writer.CreateFormFile("file", "fixture.html")
	require.NoError(t, err)
	content := []byte("<p>附件下载测试</p>")
	_, err = part.Write(content)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/admin/files/upload?article_id=%d", ts.BaseURL, ts.seedArticle(t, ts.seedKB(t, "附件库"), "附件文章", "附件正文")), &upload)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+ts.AdminToken)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := ts.Server.Client().Do(req)
	require.NoError(t, err)
	asset := assertOK(t, resp)["data"].(map[string]any)
	path := asset["url"].(string)

	for token, status := range map[string]int{"": http.StatusUnauthorized, ts.ReporterToken: http.StatusForbidden} {
		resp := ts.do(t, http.MethodGet, path, nil, token)
		require.Equal(t, status, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
	}
	get := func(header, value string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.BaseURL+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+ts.AdminToken)
		if header != "" {
			req.Header.Set(header, value)
		}
		resp, err := ts.Server.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp, body
	}
	full, body := get("", "")
	require.Equal(t, http.StatusOK, full.StatusCode)
	require.Equal(t, content, body)
	require.Equal(t, "application/octet-stream", full.Header.Get("Content-Type"))
	require.Equal(t, "nosniff", full.Header.Get("X-Content-Type-Options"))
	require.Contains(t, full.Header.Get("Content-Disposition"), "attachment;")
	modified := full.Header.Get("Last-Modified")
	require.NotEmpty(t, modified)

	partial, body := get("Range", "bytes=0-2")
	require.Equal(t, http.StatusPartialContent, partial.StatusCode)
	require.Equal(t, content[:3], body)
	require.Equal(t, fmt.Sprintf("bytes 0-2/%d", len(content)), partial.Header.Get("Content-Range"))
	validated, _ := get("If-Modified-Since", modified)
	require.Equal(t, http.StatusNotModified, validated.StatusCode)
	assertNotFound(t, ts.doAuth(t, http.MethodGet, path+"-missing", nil))
}

// ── KB CRUD ──────────────────────────────────────────────

func TestAPI_KB_Create(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	resp := ts.doAuth(t, http.MethodPost, "/api/v1/admin/knowledge-bases", map[string]interface{}{
		"name": "kb-create", "description": "test", "embedding_model": "bge-m3", "vector_dimension": 1024,
	})
	assertCode(t, resp, 0)

	var id int64
	ts.DB.Raw("SELECT id FROM knowledge_bases WHERE name = 'kb-create'").Scan(&id)
	assert.NotZero(t, id, "知识库应被创建")
}

func TestAPI_KB_CreateMissingName(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertBadRequest(t, ts.doAuth(t, http.MethodPost, "/api/v1/admin/knowledge-bases", map[string]interface{}{
		"embedding_model": "bge-m3", "vector_dimension": 1024,
	}))
}

func TestAPI_KB_CreateDuplicate(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	ts.seedKB(t, "kb-dup")
	// 同名知识库应被拒绝（可能是 10005 业务检查或 99999 DB 约束）
	resp := ts.doAuth(t, http.MethodPost, "/api/v1/admin/knowledge-bases", map[string]interface{}{
		"name": "kb-dup", "embedding_model": "bge-m3", "vector_dimension": 1024,
	})
	code := parseBody(t, resp)["code"].(float64)
	assert.True(t, code == 10005 || code == 99999, "同名知识库应失败, got code=%v", code)
}

func TestAPI_KB_PortalList(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	ts.seedKB(t, "portal-list-kb")

	body := assertOK(t, ts.doReporter(t, http.MethodGet, "/api/v1/portal/knowledge-bases", nil))
	kbs := body["data"].([]interface{})
	assert.GreaterOrEqual(t, len(kbs), 1)
	kb := kbs[0].(map[string]interface{})
	assert.NotEmpty(t, kb["name"])
	assert.NotEmpty(t, kb["description"])
	// 门户端不暴露 embedding 配置
	_, hasEmbedding := kb["embedding_model"]
	assert.False(t, hasEmbedding, "门户端不应暴露 embedding_model")
}

func TestAPI_KB_AdminList(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	ts.seedKB(t, "admin-list-kb")

	body := assertOK(t, ts.doAuth(t, http.MethodGet, "/api/v1/admin/knowledge-bases", nil))
	kbs := body["data"].([]interface{})
	assert.GreaterOrEqual(t, len(kbs), 1)
	kb := kbs[0].(map[string]interface{})
	assert.NotEmpty(t, kb["name"])
	assert.NotEmpty(t, kb["embedding_model"], "后台应含 embedding_model")
	assert.NotNil(t, kb["vector_dimension"], "后台应含 vector_dimension")
}

func TestAPI_KB_Update(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "kb-update")

	assertCode(t, ts.doAuth(t, http.MethodPut, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d", kbID),
		map[string]interface{}{"name": "kb-updated", "description": "new desc"}), 0)
}

func TestAPI_KB_UpdateNotFound(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertNotFound(t, ts.doAuth(t, http.MethodPut, "/api/v1/admin/knowledge-bases/99999",
		map[string]string{"name": "x"}))
}

func TestAPI_KB_Delete(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "kb-delete")

	assertCode(t, ts.doAuth(t, http.MethodDelete, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d", kbID), nil), 0)
}

func TestAPI_KB_DeleteCascade(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "kb-cascade")
	ts.seedArticle(t, kbID, "cascade article", "content")

	assertCode(t, ts.doAuth(t, http.MethodDelete, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d", kbID), nil), 0)

	// 删除后文章应被级联清理
	var count int64
	ts.DB.Raw("SELECT COUNT(*) FROM knowledge_articles WHERE kb_id = $1", kbID).Scan(&count)
	assert.Equal(t, int64(0), count, "级联删除后文章应为 0")
}

// ── Article CRUD ─────────────────────────────────────────

func TestAPI_Article_Create(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "article-create")
	resp := ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/articles", kbID), map[string]interface{}{
		"title": "test article", "content": "some content",
	})
	assertCode(t, resp, 0)

	var id int64
	ts.DB.Raw("SELECT id FROM knowledge_articles WHERE title = 'test article'").Scan(&id)
	assert.NotZero(t, id)
}

func TestAPI_Article_CreateWithTags(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "article-tags")
	resp := ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/articles", kbID), map[string]interface{}{
		"title": "tagged article", "content": "content", "category": "Network", "tags": []string{"VPN", "troubleshooting"},
	})
	assertCode(t, resp, 0)
}

func TestAPI_Article_CreateKBNotFound(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertNotFound(t, ts.doAuth(t, http.MethodPost, "/api/v1/admin/knowledge-bases/99999/articles", map[string]interface{}{
		"title": "x", "content": "y",
	}))
}

func TestAPI_Article_CreateMissingTitle(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "article-notitle")
	assertBadRequest(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/articles", kbID), map[string]interface{}{
		"content": "no title",
	}))
}

func TestAPI_Article_List(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "article-list")
	ts.seedArticle(t, kbID, "list article", "content")

	body := assertOK(t, ts.doAuth(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/articles", kbID), nil))
	articles := body["data"].([]interface{})
	assert.GreaterOrEqual(t, len(articles), 1)
	a := articles[0].(map[string]interface{})
	assert.NotEmpty(t, a["title"])
	assert.NotNil(t, a["status_text"])
	assert.NotNil(t, body["total"], "应含 total")
}

func TestAPI_Article_ListWithStatusFilter(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "article-filter")
	ts.seedArticle(t, kbID, "filtered article", "content")

	body := assertOK(t, ts.doAuth(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/articles?status=1", kbID), nil))
	for _, item := range body["data"].([]interface{}) {
		a := item.(map[string]interface{})
		assert.Equal(t, float64(1), a["status"], "status=1 筛选应只返回草稿")
	}
}

func TestAPI_Article_Detail(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "article-detail")
	articleID := ts.seedArticle(t, kbID, "detail article", "article content here")

	body := assertOK(t, ts.doAuth(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/articles/%d", articleID), nil))
	detail := body["data"].(map[string]interface{})
	assert.Equal(t, "detail article", detail["title"])
	assert.NotEmpty(t, detail["content"])
	assert.Equal(t, float64(1), detail["status"]) // 草稿
}

func TestAPI_Article_DetailNotFound(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertNotFound(t, ts.doAuth(t, http.MethodGet, "/api/v1/admin/articles/99999", nil))
}

func TestAPI_Article_Update(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "article-update")
	articleID := ts.seedArticle(t, kbID, "old title", "old content")

	assertCode(t, ts.doAuth(t, http.MethodPut, fmt.Sprintf("/api/v1/admin/articles/%d", articleID),
		map[string]interface{}{"title": "new title", "content": "new content", "category": "Updated"}), 0)

	body := assertOK(t, ts.doAuth(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/articles/%d", articleID), nil))
	assert.Equal(t, "new title", body["data"].(map[string]interface{})["title"])
}

// ── Review Flow ──────────────────────────────────────────

func TestAPI_Article_SubmitReview(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "review-kb")
	articleID := ts.seedArticle(t, kbID, "review article", "content")

	assertCode(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/submit-review", articleID), nil), 0)
}

func TestAPI_Article_SubmitReviewNotDraft(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "review-pending")
	articleID := ts.seedArticle(t, kbID, "pending review", "content")
	ts.DB.Exec("UPDATE knowledge_articles SET status = 2 WHERE id = $1", articleID)

	// 非草稿状态提交审核应被拒绝
	resp := ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/submit-review", articleID), nil)
	body := parseBody(t, resp)
	assert.NotEqual(t, float64(0), body["code"], "非草稿提交审核应拒绝")
}

func TestAPI_Article_ReviewApprove(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "approve-kb")
	articleID := ts.seedArticle(t, kbID, "approve me", "content")
	assertCode(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/submit-review", articleID), nil), 0)

	// 使用运维人员 token 审核（避免审核人=创建人 self-review 拒绝）
	assertCode(t, ts.doOperator(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/review", articleID),
		map[string]interface{}{"approved": true}), 0)
}

func TestAPI_Article_ReviewReject(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "reject-kb")
	articleID := ts.seedArticle(t, kbID, "reject me", "content")
	assertCode(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/submit-review", articleID), nil), 0)

	// 使用运维人员 token 审核（避免 self-review）
	assertCode(t, ts.doOperator(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/review", articleID),
		map[string]interface{}{"approved": false, "review_comment": "内容不准确"}), 0)
}

func TestAPI_Article_ReviewRejectNoComment(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "reject-nocomment")
	articleID := ts.seedArticle(t, kbID, "reject no comment", "content")
	ts.DB.Exec("UPDATE knowledge_articles SET status = 2 WHERE id = $1", articleID)

	// 驳回时必须提供 review_comment（用 operator token 避免 self-review）
	resp := ts.doOperator(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/review", articleID),
		map[string]interface{}{"approved": false})
	body := parseBody(t, resp)
	assert.NotEqual(t, float64(0), body["code"], "驳回无 comment 应拒绝")
}

func TestAPI_Article_ReviewNotInReview(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "review-draft")
	articleID := ts.seedArticle(t, kbID, "draft for review", "content")
	// 草稿直接审核 → 拒绝（用 operator token 避免 self-review）
	resp := ts.doOperator(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/review", articleID),
		map[string]interface{}{"approved": true})
	body := parseBody(t, resp)
	assert.NotEqual(t, float64(0), body["code"], "草稿直接审核应拒绝")
}

func TestAPI_Article_ReviewSelfReview(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "self-review-kb")
	articleID := ts.seedArticle(t, kbID, "self review", "content")
	assertCode(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/submit-review", articleID), nil), 0)

	// MVP 阶段允许创建人自审核（同一 admin 可走全流程）
	assertCode(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/review", articleID),
		map[string]interface{}{"approved": true}), 0)
}

// 审核消息写入失败时回滚，随后并发提交的审核只有一个结论。
func TestAPI_Article_ReviewAtomic(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "review-atomic")
	articleID := ts.seedArticle(t, kbID, "review atomic", "fixture")
	path := fmt.Sprintf("/api/v1/admin/articles/%d", articleID)
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/submit-review", nil))
	require.NoError(t, ts.DB.Exec("ALTER TABLE messages ADD CONSTRAINT fixture_no_approval CHECK (type <> 'knowledge_approved') NOT VALID").Error)
	defer func() {
		require.NoError(t, ts.DB.Exec("ALTER TABLE messages DROP CONSTRAINT IF EXISTS fixture_no_approval").Error)
	}()
	assertServerError(t, ts.doOperator(t, http.MethodPost, path+"/review", map[string]bool{"approved": true}))

	var article model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&article, articleID).Error)
	require.Equal(t, model.ArticleStatusReviewing, article.Status)
	var count int64
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action = ?", "knowledge.review").Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, ts.DB.Exec("ALTER TABLE messages DROP CONSTRAINT fixture_no_approval").Error)

	type attempt struct {
		status int
		err    error
	}
	results := make(chan attempt, 2)
	for _, decision := range []map[string]any{
		{"approved": true}, {"approved": false, "review_comment": "需要补充来源"},
	} {
		body, err := json.Marshal(decision)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.BaseURL+path+"/review", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+ts.OperatorToken)
		go func() {
			resp, err := ts.Server.Client().Do(req)
			if err != nil {
				results <- attempt{err: err}
				return
			}
			_, err = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			results <- attempt{status: resp.StatusCode, err: err}
		}()
	}
	success := 0
	for range 2 {
		result := <-results
		require.NoError(t, result.err)
		require.Contains(t, []int{http.StatusOK, http.StatusConflict, http.StatusBadRequest}, result.status)
		if result.status == http.StatusOK {
			success++
		}
	}
	require.Equal(t, 1, success)
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action = ?", "knowledge.review").Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.NoError(t, ts.DB.Model(&model.Message{}).Where("related_type = ? AND related_id = ?", "knowledge_article", articleID).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

// ── Publish / Disable / Enable ───────────────────────────

func TestAPI_Article_Publish(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "publish-kb")
	articleID := ts.seedArticle(t, kbID, "publish me", "content for publishing")
	path := fmt.Sprintf("/api/v1/admin/articles/%d", articleID)
	// 独立连接池和热索引模拟另一个服务进程，由共享数据库判断版本。
	peerDB, err := database.Init(apiDatabaseConfig())
	require.NoError(t, err)
	peerSQL, err := peerDB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peerSQL.Close()) })
	peerRepo := knowledge.NewKnowledgeRepo(peerDB)
	peer := rag.NewBM25Retriever(fixtureSegmenter{}, time.Hour).WithSource(peerRepo)
	results, err := peer.Retrieve(t.Context(), "publishing", kbID, 5)
	require.NoError(t, err)
	require.Empty(t, results, "先缓存空索引，确保发布走增量更新")
	assertCode(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/submit-review", articleID), nil), 0)
	// 用 operator 审核（避免 self-review）
	assertCode(t, ts.doOperator(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/review", articleID),
		map[string]interface{}{"approved": true}), 0)

	require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs ADD CONSTRAINT fixture_publish_fail CHECK (action <> 'knowledge.publish') NOT VALID").Error)
	defer func() {
		require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT IF EXISTS fixture_publish_fail").Error)
	}()
	assertServerError(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
	var unchanged model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&unchanged, articleID).Error)
	require.Equal(t, model.ArticleStatusApproved, unchanged.Status)
	require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT fixture_publish_fail").Error)
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
	var published int64
	require.NoError(t, ts.DB.Table("audit_logs").Where("action = ? AND target_id = ? AND operator_id = ?", "knowledge.publish", articleID, ts.AdminID).Count(&published).Error)
	require.Equal(t, int64(1), published)
	require.Eventually(t, func() bool {
		var path string
		return ts.DB.Raw("SELECT minio_path FROM knowledge_articles WHERE id = ? AND process_status = 'completed'", articleID).
			Scan(&path).Error == nil && strings.Contains(path, "/published/")
	}, 5*time.Second, 100*time.Millisecond)
	var chunks int64
	require.NoError(t, ts.DB.Table("knowledge_chunks").Where("article_id = ?", articleID).Count(&chunks).Error)
	require.Positive(t, chunks)

	require.Eventually(t, func() bool {
		results, err := peer.Retrieve(t.Context(), "publishing", kbID, 5)
		return err == nil && len(results) == 1 && results[0].ArticleID == articleID
	}, 5*time.Second, 50*time.Millisecond)

	// 回滚状态变更也回滚索引版本，对端仍能检索当前文章。
	publishedRevision, err := peerRepo.BM25Revision(t.Context(), kbID)
	require.NoError(t, err)
	tx := ts.DB.Begin()
	require.NoError(t, tx.Error)
	rollbackRepo := knowledge.NewKnowledgeRepo(tx)
	reread, err := rollbackRepo.FindArticleByID(t.Context(), articleID)
	require.NoError(t, err)
	changeErr := rollbackRepo.UpdateArticleDisable(t.Context(), reread, nil)
	rollbackErr := tx.Rollback().Error
	require.NoError(t, changeErr)
	require.NoError(t, rollbackErr)
	revision, err := peerRepo.BM25Revision(t.Context(), kbID)
	require.NoError(t, err)
	require.Equal(t, publishedRevision, revision)
	results, err = peer.Retrieve(t.Context(), "publishing", kbID, 5)
	require.NoError(t, err)
	require.Len(t, results, 1)

	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/disable", nil))
	results, err = peer.Retrieve(t.Context(), "publishing", kbID, 5)
	require.NoError(t, err)
	require.Empty(t, results, "停用文章不参与关键词召回")

	require.Eventually(t, func() bool {
		var file string
		return ts.DB.Raw("SELECT minio_path FROM knowledge_articles WHERE id = ?", articleID).
			Scan(&file).Error == nil && strings.Contains(file, "/draft/")
	}, 5*time.Second, 50*time.Millisecond)
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/enable", nil))
	require.Eventually(t, func() bool {
		var article model.KnowledgeArticle
		return ts.DB.First(&article, articleID).Error == nil && article.Status == model.ArticleStatusPublished &&
			article.ProcessStatus == "completed" && strings.Contains(article.MinioPath, "/published/")
	}, 5*time.Second, 50*time.Millisecond)
	results, err = peer.Retrieve(t.Context(), "publishing", kbID, 5)
	require.NoError(t, err)
	require.Len(t, results, 1, "重新启用并索引后，对端恢复检索")
	require.Equal(t, articleID, results[0].ArticleID)
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/disable", nil))
	assertOK(t, ts.doAuth(t, http.MethodPut, path, map[string]string{"title": "publish me", "content": "content for replacement"}))
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/submit-review", nil))
	assertOK(t, ts.doOperator(t, http.MethodPost, path+"/review", map[string]bool{"approved": true}))
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
	require.Eventually(t, func() bool {
		results, err := peer.Retrieve(t.Context(), "replacement", kbID, 5)
		return err == nil && len(results) == 1 && results[0].ArticleID == articleID
	}, 5*time.Second, 50*time.Millisecond)
	results, err = peer.Retrieve(t.Context(), "publishing", kbID, 5)
	require.NoError(t, err)
	require.Empty(t, results, "重新发布后旧词项应移除")

	assertOK(t, ts.doAuth(t, http.MethodDelete, path, nil))
	results, err = peer.Retrieve(t.Context(), "replacement", kbID, 5)
	require.NoError(t, err)
	require.Empty(t, results, "删除应移除已缓存文章")
	changes, err := peerRepo.BM25Snapshot(t.Context(), kbID, &publishedRevision)
	require.NoError(t, err)
	require.Greater(t, changes.Revision, publishedRevision)
	require.Equal(t, []int64{articleID}, changes.ArticleIDs)
	require.Empty(t, changes.Documents)

	assertOK(t, ts.doAuth(t, http.MethodDelete, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d", kbID), nil))
	revision, err = peerRepo.BM25Revision(t.Context(), kbID)
	require.NoError(t, err)
	require.Negative(t, revision)
	var changeCount int64
	require.NoError(t, peerDB.Table("knowledge_bm25_changes").Where("kb_id = ?", kbID).Count(&changeCount).Error)
	require.Zero(t, changeCount)
}

// 新索引提交失败时保留原分块及提交前的计数，随后从同一文章的草稿正文重试。
func TestAPI_Article_ReindexCommitsChunkCountWithVectors(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "atomic-index")
	id := ts.seedArticle(t, kbID, "索引切换", "原版正文")
	path := fmt.Sprintf("/api/v1/admin/articles/%d", id)
	review := func() {
		assertOK(t, ts.doAuth(t, http.MethodPost, path+"/submit-review", nil))
		assertOK(t, ts.doOperator(t, http.MethodPost, path+"/review", map[string]bool{"approved": true}))
	}
	waitStatus := func(status string) model.KnowledgeArticle {
		t.Helper()
		var current model.KnowledgeArticle
		require.Eventually(t, func() bool {
			return ts.DB.First(&current, id).Error == nil && current.ProcessStatus == status
		}, 5*time.Second, 40*time.Millisecond)
		return current
	}
	readChunks := func() []model.KnowledgeChunk {
		t.Helper()
		var chunks []model.KnowledgeChunk
		require.NoError(t, ts.DB.Where("article_id = ?", id).Order("chunk_index").Find(&chunks).Error)
		return chunks
	}
	review()
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
	before := waitStatus("completed")
	original := readChunks()
	require.Len(t, original, before.ChunkCount)
	require.Positive(t, before.ChunkCount)

	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/disable", nil))
	assertOK(t, ts.doAuth(t, http.MethodPut, path, map[string]string{
		"title": "索引切换", "content": strings.Repeat("新版内容要求审核人员逐项比对运维证据。", 120),
	}))
	review()
	var staged model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&staged, id).Error)
	const constraint = "fixture_reject_index_commit"
	require.NoError(t, ts.DB.Exec(fmt.Sprintf(
		"ALTER TABLE knowledge_articles ADD CONSTRAINT %s CHECK (id <> %d OR process_status <> 'completed') NOT VALID",
		constraint, id)).Error)
	drop := func() {
		require.NoError(t, ts.DB.Exec("ALTER TABLE knowledge_articles DROP CONSTRAINT IF EXISTS "+constraint).Error)
	}
	defer drop()
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
	failed := waitStatus("failed")
	require.Contains(t, failed.ProcessError, constraint)
	require.Equal(t, original, readChunks())
	require.Equal(t, staged.ChunkCount, failed.ChunkCount)

	drop()
	retry := fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/documents/%d/retry", kbID, id)
	assertOK(t, ts.doAuth(t, http.MethodPost, retry, nil))
	complete := waitStatus("completed")
	replaced := readChunks()
	require.Greater(t, len(replaced), len(original))
	require.Len(t, replaced, complete.ChunkCount)
	require.NotEqual(t, original[0].ID, replaced[0].ID)
	require.True(t, slices.ContainsFunc(replaced, func(chunk model.KnowledgeChunk) bool {
		return strings.Contains(chunk.Content, "新版内容")
	}))
}

// 两路检索在在线重建运行及失败时继续读取旧分块，成功后切换。
func TestAPI_Article_OnlineReindexKeepsBothSearchRoutes(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "online-index")
	id := ts.seedArticle(t, kbID, "在线重建？", "newmigrationword 新的索引正文：ＡＢＣ")
	path := fmt.Sprintf("/api/v1/admin/articles/%d", id)
	assertForbidden(t, ts.doReporter(t, http.MethodPost, path+"/reindex", nil))
	assertConflict(t, ts.doAuth(t, http.MethodPost, path+"/reindex", nil))
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/submit-review", nil))
	assertOK(t, ts.doOperator(t, http.MethodPost, path+"/review", map[string]bool{"approved": true}))
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
	var article model.KnowledgeArticle
	require.Eventually(t, func() bool {
		return ts.DB.First(&article, id).Error == nil && article.ProcessStatus == "completed" &&
			strings.Contains(article.MinioPath, "/published/")
	}, 5*time.Second, 40*time.Millisecond)
	require.NoError(t, ts.DB.Model(&model.KnowledgeChunk{}).Where("article_id = ?", id).
		Updates(map[string]any{"content": "oldmigrationword 旧索引分块", "chunk_hash": ""}).Error)

	repo := knowledge.NewKnowledgeRepo(ts.DB)
	bm25 := rag.NewBM25Retriever(fixtureSegmenter{}, time.Hour).WithSource(repo)
	pg, err := adapter.NewPgvectorStore(ts.DB)
	require.NoError(t, err)
	vector := rag.NewVectorRetriever(rag.NewEmbedder(fixtureEmbedding{}, 10), pg)
	assertVisible := func(query string, fullBody bool) {
		t.Helper()
		for _, retriever := range []rag.Retriever{bm25, vector} {
			got, err := retriever.Retrieve(t.Context(), query, kbID, 1)
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Equal(t, id, got[0].ArticleID)
			require.Contains(t, got[0].Content, query)
			require.Equal(t, fullBody, got[0].FullBody, "只有重建后的完整正文能标记全文")
			if fullBody {
				require.Equal(t, "# 在线重建？\n\nnewmigrationword 新的索引正文：ＡＢＣ", got[0].Content)
			}
		}
	}
	assertVisible("oldmigrationword", false)
	// 将触发器切回旧列集合，再模拟带现有文章的库升级。
	require.NoError(t, ts.DB.Exec("DROP TRIGGER knowledge_articles_bm25_revision ON knowledge_articles").Error)
	require.NoError(t, ts.DB.Exec(`CREATE TRIGGER knowledge_articles_bm25_revision
		AFTER INSERT OR UPDATE OF status, process_status, title, tags, article_type, source_type OR DELETE
		ON knowledge_articles FOR EACH ROW EXECUTE FUNCTION record_knowledge_bm25_change()`).Error)
	require.NoError(t, database.AutoMigrate(ts.DB, 1536))
	assertVisible("oldmigrationword", false)
	revision, err := repo.BM25Revision(t.Context(), kbID)
	require.NoError(t, err)

	const reject = "fixture_reject_online_reindex"
	require.NoError(t, ts.DB.Exec(`CREATE FUNCTION fixture_wait_reindex() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock(696382); RETURN NEW; END $$`).Error)
	defer func() {
		require.NoError(t, ts.DB.Exec("DROP TRIGGER IF EXISTS fixture_wait_reindex ON knowledge_articles").Error)
		require.NoError(t, ts.DB.Exec("DROP FUNCTION IF EXISTS fixture_wait_reindex()").Error)
	}()
	require.NoError(t, ts.DB.Exec(`CREATE TRIGGER fixture_wait_reindex BEFORE UPDATE OF process_status ON knowledge_articles
		FOR EACH ROW WHEN (OLD.serving_previous_index AND NEW.process_status = 'completed')
		EXECUTE FUNCTION fixture_wait_reindex()`).Error)
	require.NoError(t, ts.DB.Exec(`ALTER TABLE knowledge_articles ADD CONSTRAINT `+reject+
		` CHECK (id <> `+fmt.Sprint(id)+` OR process_status <> 'completed') NOT VALID`).Error)
	dropReject := func() {
		require.NoError(t, ts.DB.Exec("ALTER TABLE knowledge_articles DROP CONSTRAINT IF EXISTS "+reject).Error)
	}
	defer dropReject()
	blocker := ts.DB.Begin()
	require.NoError(t, blocker.Error)
	defer blocker.Rollback()
	require.NoError(t, blocker.Exec("SELECT pg_advisory_xact_lock(696382)").Error)

	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/reindex", nil))
	require.Eventually(t, func() bool {
		return ts.DB.First(&article, id).Error == nil && article.ProcessStatus == "indexing" && article.ServingPreviousIndex
	}, 5*time.Second, 30*time.Millisecond)
	assertConflict(t, ts.doAuth(t, http.MethodPost, path+"/reindex", nil))
	assertVisible("oldmigrationword", false)
	during, err := repo.BM25Revision(t.Context(), kbID)
	require.NoError(t, err)
	require.Equal(t, revision, during)
	require.NoError(t, blocker.Commit().Error)

	require.Eventually(t, func() bool {
		return ts.DB.First(&article, id).Error == nil && article.ProcessStatus == "failed"
	}, 5*time.Second, 30*time.Millisecond)
	require.True(t, article.ServingPreviousIndex)
	require.Contains(t, article.ProcessError, reject)
	assertVisible("oldmigrationword", false)
	dropReject()
	assertOK(t, ts.doAuth(t, http.MethodPost,
		fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/documents/%d/retry", kbID, id), nil))
	require.Eventually(t, func() bool {
		return ts.DB.First(&article, id).Error == nil && article.ProcessStatus == "completed" && !article.ServingPreviousIndex
	}, 5*time.Second, 30*time.Millisecond)
	assertVisible("newmigrationword", true)
	old, err := bm25.Retrieve(t.Context(), "oldmigrationword", kbID, 1)
	require.NoError(t, err)
	require.Empty(t, old)
	after, err := repo.BM25Revision(t.Context(), kbID)
	require.NoError(t, err)
	require.Greater(t, after, revision)
	var audits int64
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action = ? AND target_id = ?", "knowledge.reindex", id).Count(&audits).Error)
	require.EqualValues(t, 1, audits)
}

// 队列满时已登记的重建在数据库等待，旧索引在整批切换中持续可查。
func TestAPI_Article_OnlineReindexWaitsForQueueCapacity(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "online-index-backlog")
	vectorStore, err := adapter.NewPgvectorStore(ts.DB)
	require.NoError(t, err)
	embedder := rag.NewEmbedder(fixtureEmbedding{}, 20)
	processor := rag.NewProcessor(parser.NewParser(), rag.NewChunker(500, 100), embedder, vectorStore, nil, 1)
	knowledge.WithProcessor(processor)(ts.knowledgeSvc)
	knowledge.WithStorage(nil)(ts.knowledgeSvc)
	defer processor.Stop()
	unblock, started := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	defer release()
	require.NoError(t, processor.Submit(rag.ProcessTask{OnStatusChange: func(_ int64, status, _ string) {
		if status == "parsing" {
			close(started)
			<-unblock
		}
	}}))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("未占用索引处理线程")
	}
	size := processor.FreeQueueSlots()
	require.Positive(t, size)
	for range size {
		require.NoError(t, processor.Submit(rag.ProcessTask{}))
	}
	require.Zero(t, processor.FreeQueueSlots())

	const total = 12
	for i := range total {
		article := model.KnowledgeArticle{KBID: kbID, Title: fmt.Sprintf("重建样本 %d", i),
			Content: "migrationhealth newcontent", Status: model.ArticleStatusPublished,
			ProcessStatus: "completed", ChunkCount: 1}
		require.NoError(t, ts.DB.Create(&article).Error)
		embedding := make([]float32, 1536)
		embedding[0] = 1
		require.NoError(t, vectorStore.ReplaceVectors(t.Context(), article.ID, []adapter.VectorChunk{{
			ArticleID: article.ID, KBID: kbID, Content: "migrationhealth oldcontent", Embedding: embedding,
			EmbeddingModel: "bge-m3", VectorDimension: 1536,
		}}))
		assertOK(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/reindex", article.ID), nil))
	}
	var pending int64
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where(
		"kb_id = ? AND serving_previous_index AND process_status = 'processing' AND next_retry_at IS NOT NULL AND process_retry_count = 0", kbID).
		Count(&pending).Error)
	require.EqualValues(t, total, pending)

	vector := rag.NewVectorRetriever(embedder, vectorStore)
	recall := func() {
		t.Helper()
		for _, route := range []rag.Retriever{ts.bm25, vector} {
			results, err := route.Retrieve(t.Context(), "migrationhealth", kbID, total)
			require.NoError(t, err)
			require.Len(t, results, total, "重建期间已发布文章应持续可查")
		}
	}
	recall()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		ts.knowledgeSvc.StartRetryScanner(ctx, 25*time.Millisecond)
	}()
	defer func() { cancel(); <-scannerDone }()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	draining := time.Now()
	release()
	for {
		recall()
		var completed int64
		require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where(
			"kb_id = ? AND NOT serving_previous_index AND process_status = 'completed' AND next_retry_at IS NULL AND process_retry_count = 0", kbID).
			Count(&completed).Error)
		if completed == total {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("只完成 %d/%d 篇重建", completed, total)
		case <-ticker.C:
		}
	}
	want, err := ts.bm25.Retrieve(t.Context(), "newcontent", kbID, total)
	require.NoError(t, err)
	require.Len(t, want, total)
	t.Logf("单处理线程恢复 %d 篇等待入队的在线重建，耗时 %s", total, time.Since(draining).Round(time.Millisecond))
}

// 两路检索使用相同的发布状态和元数据规则，离线重新发布期间旧分块不可召回。
func TestAPI_SearchIndexMetadataAndReadiness(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "search-index-metadata")
	articleID := ts.seedArticle(t, kbID, "search terms", "content for metadata retrieval")
	path := fmt.Sprintf("/api/v1/admin/articles/%d", articleID)
	assertOK(t, ts.doAuth(t, http.MethodPut, path, map[string]any{
		"title": "search terms", "content": "content for metadata retrieval",
		"article_type": "guide", "tags": []string{"release-tag"},
	}))
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/submit-review", nil))
	assertOK(t, ts.doOperator(t, http.MethodPost, path+"/review", map[string]bool{"approved": true}))
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
	require.Eventually(t, func() bool {
		var storedPath string
		return ts.DB.Raw("SELECT minio_path FROM knowledge_articles WHERE id = ? AND process_status = 'completed'", articleID).
			Scan(&storedPath).Error == nil && strings.Contains(storedPath, "/published/")
	}, 5*time.Second, 50*time.Millisecond)

	vector, err := adapter.NewPgvectorStore(ts.DB)
	require.NoError(t, err)
	embedding := make([]float32, 1536)
	embedding[0] = 1
	tags := []string{"missing-tag", "release-tag"}
	vectorMatches, err := vector.CosineSearchFiltered(t.Context(), kbID, embedding, 5, adapter.VectorSearchFilter{ArticleType: "guide", Tags: tags})
	require.NoError(t, err)
	require.Len(t, vectorMatches, 1)
	require.Equal(t, articleID, vectorMatches[0].ArticleID)
	vectorMatches, err = vector.CosineSearchFiltered(t.Context(), kbID, embedding, 5, adapter.VectorSearchFilter{ArticleType: "reference", Tags: tags})
	require.NoError(t, err)
	require.Empty(t, vectorMatches)
	// 不同模型用相同维度时，旧向量即使更相似也不进入查询结果。
	require.NoError(t, vector.BatchInsert(t.Context(), []adapter.VectorChunk{{
		ArticleID: articleID, KBID: kbID, Content: "legacy embedding",
		ChunkIndex: 20, Embedding: embedding, EmbeddingModel: "legacy-model", VectorDimension: len(embedding),
	}}))
	retriever := rag.NewVectorRetriever(ts.embedder, vector)
	matches, err := retriever.RetrieveFiltered(t.Context(), "metadata", kbID, 5, rag.MetaFilter{ArticleType: "guide", Tags: tags})
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.Equal(t, articleID, matches[0].ArticleID)
	require.NotContains(t, matches[0].Content, "legacy embedding")
	ts.embedder.SetClient(fixtureEmbedding{model: "new-model"})
	matches, err = retriever.RetrieveFiltered(t.Context(), "metadata", kbID, 5, rag.MetaFilter{ArticleType: "guide", Tags: tags})
	require.NoError(t, err)
	require.Empty(t, matches)
	newKBID := ts.seedKB(t, "search-index-after-model-reload")
	var newKB model.KnowledgeBase
	require.NoError(t, ts.DB.First(&newKB, newKBID).Error)
	require.Equal(t, "new-model", newKB.EmbeddingModel)
	bm25Matches, err := ts.bm25.RetrieveFiltered(t.Context(), "metadata", kbID, 5, rag.MetaFilter{ArticleType: "guide", Tags: tags})
	require.NoError(t, err)
	require.Len(t, bm25Matches, 1)
	require.Equal(t, articleID, bm25Matches[0].ArticleID)

	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/disable", nil))
	// 固定重新发布的中间状态，保留停用前的持久化分块。
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where("id = ?", articleID).Updates(map[string]any{
		"status": model.ArticleStatusPublished, "process_status": "processing",
	}).Error)
	var chunkCount int64
	require.NoError(t, ts.DB.Table("knowledge_chunks").Where("article_id = ?", articleID).Count(&chunkCount).Error)
	require.Positive(t, chunkCount)
	vectorMatches, err = vector.CosineSearch(t.Context(), kbID, embedding, 5)
	require.NoError(t, err)
	require.Empty(t, vectorMatches)
	bm25Matches, err = ts.bm25.Retrieve(t.Context(), "metadata", kbID, 5)
	require.NoError(t, err)
	require.Empty(t, bm25Matches)
	repo := knowledge.NewKnowledgeRepo(ts.DB)
	cold, err := rag.NewBM25Retriever(fixtureSegmenter{}, time.Hour).WithSource(repo).
		Retrieve(t.Context(), "metadata", kbID, 5)
	require.NoError(t, err)
	require.Empty(t, cold)
}

func TestAPI_Article_PublishNotApproved(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "publish-draft")
	articleID := ts.seedArticle(t, kbID, "draft publish attempt", "content")

	// 草稿不能直接发布
	resp := ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/publish", articleID), nil)
	body := parseBody(t, resp)
	assert.NotEqual(t, float64(0), body["code"], "草稿不能直接发布")
}

func TestAPI_Article_DisableNotPublished(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "disable-draft")
	articleID := ts.seedArticle(t, kbID, "disable draft", "content")

	// 非已发布状态不能停用
	assertBadRequest(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/disable", articleID), nil))
}

func TestAPI_Article_EnableNotDisabled(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "enable-draft")
	articleID := ts.seedArticle(t, kbID, "enable draft", "content")

	// 非已停用状态不能启用
	assertBadRequest(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/articles/%d/enable", articleID), nil))
}

// ── Document Upload ──────────────────────────────────────

func TestAPI_Document_Status(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "doc-status-kb")
	ts.DB.Exec(`INSERT INTO knowledge_articles (kb_id, title, content, source_type, process_status, status, created_by, created_at, updated_at)
		VALUES ($1, 'test.pdf', 'content', 2, 'pending', 1, $2, NOW(), NOW())`, kbID, ts.AdminID)
	var docID int64
	ts.DB.Raw("SELECT id FROM knowledge_articles WHERE title = 'test.pdf'").Scan(&docID)

	body := assertOK(t, ts.doAuth(t, http.MethodGet,
		fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/documents/%d/status", kbID, docID), nil))
	status := body["data"].(map[string]interface{})
	assert.Equal(t, "test.pdf", status["file_name"])
	assert.Equal(t, "pending", status["process_status"])
}

func TestAPI_Document_StatusNotFound(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "doc-404-kb")
	assertNotFound(t, ts.doAuth(t, http.MethodGet,
		fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/documents/99999/status", kbID), nil))
}

type countedIndexEmbedder struct{ calls atomic.Int32 }

func (e *countedIndexEmbedder) Embed(ctx context.Context, texts []string, name string) ([][]float32, int, error) {
	e.calls.Add(1)
	result, err := (fixtureEmbedding{}).CreateEmbeddings(ctx, adapter.EmbeddingRequest{Model: name, Input: texts})
	if err != nil {
		return nil, 0, err
	}
	return result.Embeddings, 0, nil
}

// 旧任务仍在内存队列时由扫描器接管，只有新版本会调用向量模型。
func TestAPI_Document_StaleQueuedJobSkipsEmbedding(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	vector, err := adapter.NewPgvectorStore(ts.DB)
	require.NoError(t, err)
	embedder := &countedIndexEmbedder{}
	processor := rag.NewProcessor(parser.NewParser(), rag.NewChunker(500, 100), embedder, vector, nil, 1)
	knowledge.WithProcessor(processor)(ts.knowledgeSvc)
	knowledge.WithStorage(nil)(ts.knowledgeSvc)
	defer processor.Stop()
	started, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	defer release()
	require.NoError(t, processor.Submit(rag.ProcessTask{OnStatusChange: func(_ int64, status, _ string) {
		if status == "parsing" {
			close(started)
			<-unblock
		}
	}}))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("未占用索引处理线程")
	}

	kbID := ts.seedKB(t, "index-adoption")
	articleID := ts.seedArticle(t, kbID, "任务接管", "deduplicatedword 索引任务接管正文")
	path := fmt.Sprintf("/api/v1/admin/articles/%d", articleID)
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/submit-review", nil))
	assertOK(t, ts.doOperator(t, http.MethodPost, path+"/review", map[string]bool{"approved": true}))
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
	var queued model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&queued, articleID).Error)
	require.NoError(t, ts.DB.Model(&queued).UpdateColumn("updated_at", time.Now().Add(-time.Hour)).Error)

	ctx, cancel := context.WithCancel(t.Context())
	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		ts.knowledgeSvc.StartRetryScanner(ctx, 20*time.Millisecond)
	}()
	defer func() { cancel(); <-scannerDone }()
	waitForState := func(status string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var current model.KnowledgeArticle
			return ts.DB.First(&current, articleID).Error == nil && current.ProcessStatus == status &&
				current.ProcessingVersion == queued.ProcessingVersion+1
		}, 5*time.Second, 25*time.Millisecond)
	}
	waitForState("processing")
	release()
	waitForState("completed")
	require.EqualValues(t, 1, embedder.calls.Load())
	results, err := ts.bm25.Retrieve(t.Context(), "deduplicatedword", kbID, 5)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, articleID, results[0].ArticleID)
}

// 停机中断不消耗重试额度，恢复扫描器会处理已登记的文章。
func TestAPI_Document_ResumesAfterProcessorShutdown(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	vector, err := adapter.NewPgvectorStore(ts.DB)
	require.NoError(t, err)
	files, err := storage.NewLocalStorageClient(t.TempDir(), "cognik-documents")
	require.NoError(t, err)
	knowledge.WithStorage(files)(ts.knowledgeSvc)
	newProcessor := func() *rag.Processor {
		return rag.NewProcessor(parser.NewParser(), rag.NewChunker(500, 100), rag.NewEmbedder(fixtureEmbedding{}, 20), vector, files, 1)
	}
	processor := newProcessor()
	knowledge.WithProcessor(processor)(ts.knowledgeSvc)
	defer processor.Stop()
	started, unblock := make(chan struct{}), make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(unblock) })
	require.NoError(t, processor.Submit(rag.ProcessTask{
		Content: "占用处理队列",
		OnStatusChange: func(_ int64, status, _ string) {
			if status == "parsing" {
				close(started)
				<-unblock
			}
		},
	}))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("未占用索引处理线程")
	}

	kbID := ts.seedKB(t, "doc-interrupted")
	articleID := ts.seedArticle(t, kbID, "索引恢复", "文档索引完成后可检索 恢复样本")
	path := fmt.Sprintf("/api/v1/admin/articles/%d", articleID)
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/submit-review", nil))
	assertOK(t, ts.doOperator(t, http.MethodPost, path+"/review", map[string]bool{"approved": true}))
	assertOK(t, ts.doAuth(t, http.MethodPost, path+"/publish", nil))
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where("id = ?", articleID).Update("process_retry_count", 2).Error)

	stopped := make(chan struct{})
	go func() { processor.Stop(); close(stopped) }()
	require.Eventually(t, func() bool {
		err := processor.Submit(rag.ProcessTask{})
		return err != nil && strings.Contains(err.Error(), "已关闭")
	}, 3*time.Second, 20*time.Millisecond)
	release.Do(func() { close(unblock) })
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("索引处理器未退出")
	}
	var interrupted model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&interrupted, articleID).Error)
	require.Equal(t, "failed", interrupted.ProcessStatus)
	require.NotNil(t, interrupted.NextRetryAt)
	require.Equal(t, 2, interrupted.ProcessRetryCount)

	replacement := newProcessor()
	defer replacement.Stop()
	knowledge.WithProcessor(replacement)(ts.knowledgeSvc)
	ctx, cancel := context.WithCancel(t.Context())
	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		ts.knowledgeSvc.StartRetryScanner(ctx, 20*time.Millisecond)
	}()
	defer func() { cancel(); <-scannerDone }()
	waitForIndex := func(version int64) {
		t.Helper()
		require.Eventually(t, func() bool {
			var current model.KnowledgeArticle
			return ts.DB.First(&current, articleID).Error == nil && current.ProcessStatus == "completed" &&
				current.ProcessingVersion == version && strings.Contains(current.MinioPath, "/published/")
		}, 5*time.Second, 30*time.Millisecond)
	}
	waitForIndex(interrupted.ProcessingVersion + 1)
	results, err := ts.bm25.Retrieve(t.Context(), "恢复样本", kbID, 5)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, articleID, results[0].ArticleID)

	// 手动重试同样走正式入口。
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where("id = ?", articleID).
		Updates(map[string]any{"process_status": "failed", "next_retry_at": nil}).Error)
	assertOK(t, ts.doAuth(t, http.MethodPost,
		fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/documents/%d/retry", kbID, articleID), nil))
	waitForIndex(interrupted.ProcessingVersion + 2)
}

func TestAPI_Document_RetryNotFailed(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "doc-NOFail")
	ts.DB.Exec(`INSERT INTO knowledge_articles (kb_id, title, content, source_type, process_status, status, created_by, created_at, updated_at)
		VALUES ($1, 'pending.pdf', 'content', 2, 'pending', 1, $2, NOW(), NOW())`, kbID, ts.AdminID)
	var docID int64
	ts.DB.Raw("SELECT id FROM knowledge_articles WHERE title = 'pending.pdf'").Scan(&docID)

	// 非 failed 状态不能重试
	resp := ts.doAuth(t, http.MethodPost,
		fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/documents/%d/retry", kbID, docID), nil)
	body := parseBody(t, resp)
	assert.NotEqual(t, float64(0), body["code"], "非 failed 状态重试应拒绝")
}
