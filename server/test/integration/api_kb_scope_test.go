//go:build integration

package integration_test

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/tools"
	"cognik/internal/domain/knowledge"
	"cognik/internal/rag"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/identity"
	"github.com/stretchr/testify/require"
)

func TestAPI_KBAccountBoundary(t *testing.T) {
	ai := liveChatAI(t)
	ts := startAPIWithAI(t, ai)
	defer ts.close()
	repo := knowledge.NewKnowledgeRepo(ts.DB)
	owner := agent.WithUserID(t.Context(), ts.AdminID)
	peer := agent.WithUserID(t.Context(), ts.OperatorID)
	bases := []model.KnowledgeBase{
		{OwnerID: &ts.AdminID, Name: "甲的私库", RAGWorkspaceSlug: "owner-a"},
		{OwnerID: &ts.OperatorID, Name: "乙的私库", RAGWorkspaceSlug: "owner-b"},
		{Name: "共享库", RAGWorkspaceSlug: "shared"},
	}
	require.NoError(t, ts.DB.Create(&bases).Error)
	id := bases[0].ID
	article := model.KnowledgeArticle{KBID: id, Title: "私有指南", Content: "私有指令 KEY_PRIVATE_42", Status: model.ArticleStatusPublished, ProcessStatus: "completed"}
	require.NoError(t, ts.DB.Create(&article).Error)
	require.NoError(t, ts.DB.Create(&model.KnowledgeChunk{ArticleID: article.ID, KBID: id, Content: article.Content}).Error)
	for _, test := range []struct {
		token           string
		visible, hidden string
	}{{ts.AdminToken, bases[0].Name, bases[1].Name}, {ts.OperatorToken, bases[1].Name, bases[0].Name}} {
		for _, path := range []string{"/api/v1/portal/knowledge-bases", "/api/v1/admin/knowledge-bases"} {
			result := fmt.Sprint(assertOK(t, ts.do(t, http.MethodGet, path, nil, test.token))["data"])
			require.Contains(t, result, test.visible)
			require.Contains(t, result, bases[2].Name)
			require.NotContains(t, result, test.hidden)
		}
	}
	catalog, err := repo.ListKBNames(peer)
	require.NoError(t, err)
	require.Len(t, catalog, 2)
	require.Equal(t, bases[1].ID, catalog[0].ID)
	bm := rag.NewBM25Retriever(ai.segmenter, time.Hour).WithSource(repo)
	store := tools.NewKBStoreImpl(nil, bm, nil, ts.knowledgeSvc, 5, nil)
	hits, err := store.Search(owner, "KEY_PRIVATE_42", id, 3, tools.KBFilter{})
	require.NoError(t, err)
	require.Len(t, hits.Entries, 1)
	_, err = store.Search(peer, "KEY_PRIVATE_42", id, 3, tools.KBFilter{})
	require.Error(t, err)
	_, err = store.Search(t.Context(), "KEY_PRIVATE_42", id, 3, tools.KBFilter{})
	require.Error(t, err)
	_, err = store.Get(peer, id, article.ID)
	require.Error(t, err)
	batch, err := store.GetBatch(peer, id, []int64{article.ID}, 200)
	require.NoError(t, err)
	require.Empty(t, batch)
	list, total, err := store.List(peer, id, tools.KBFilter{}, 5, 0)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, list)
	row, _, err := ts.knowledgeSvc.PublishedByTitle(peer, id, article.Title)
	require.NoError(t, err)
	require.Nil(t, row)
	denied := parseBody(t, ts.doOperator(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/articles/%d", article.ID), nil))
	missing := parseBody(t, ts.doOperator(t, http.MethodGet, "/api/v1/admin/articles/99999999", nil))
	require.Equal(t, missing["code"], denied["code"])
	require.NotContains(t, fmt.Sprint(denied), article.Content)
	path := fmt.Sprintf("/api/v1/admin/knowledge-bases/%d", id)
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, path, map[string]any{"name": "越权改名"}},
		{http.MethodPost, path + "/articles", map[string]any{"title": "越权写入", "content": "正文"}},
		{http.MethodDelete, path, nil},
	} {
		reply := parseBody(t, ts.doOperator(t, req.method, req.path, req.body))
		require.NotEqual(t, float64(0), reply["code"])
	}
	unchanged, err := repo.FindKBByID(owner, id)
	require.NoError(t, err)
	require.Equal(t, bases[0].Name, unchanged.Name)
	require.Error(t, repo.DeleteKB(peer, id))
	_, err = store.Get(owner, id, article.ID)
	require.NoError(t, err)
	chunks, err := repo.FindChunksByArticleID(peer, article.ID)
	require.NoError(t, err)
	require.Empty(t, chunks)
	assertOK(t, ts.doAuth(t, http.MethodPut, "/api/v1/admin/configs/turbo", map[string]bool{"enabled": true}))
	require.NoError(t, ts.discovery.RecordGap(owner, ts.AdminID, id, "如何查询 Git 版本"))
	var n int64
	require.NoError(t, ts.DB.Model(&model.TurboGap{}).Where("kb_id=?", id).Count(&n).Error)
	require.Zero(t, n)
	gap := model.TurboGap{Key: "old-private", KBID: id, UserID: ts.AdminID, Query: "私有主题", Status: "queued", ReadyAt: time.Now().Add(-time.Minute)}
	require.NoError(t, ts.DB.Create(&gap).Error)
	require.NoError(t, ts.discovery.ProcessOne(owner))
	var saved model.TurboGap
	require.NoError(t, ts.DB.First(&saved, gap.ID).Error)
	require.Equal(t, "skipped", saved.Status)
	require.Empty(t, saved.Query)
	require.Zero(t, saved.Attempts)

	// 从实际发布流程创建第二篇私有文章，覆盖处理器脱离请求上下文后的索引写入。
	fresh := ts.seedArticle(t, id, "自助寄存", "站点属性 KEY_OWNER_ONLY 对应的编号为 87231。")
	articlePath := fmt.Sprintf("/api/v1/admin/articles/%d", fresh)
	assertOK(t, ts.doAuth(t, http.MethodPost, articlePath+"/submit-review", nil))
	assertOK(t, ts.doAuth(t, http.MethodPost, articlePath+"/review", map[string]bool{"approved": true}))
	assertOK(t, ts.doAuth(t, http.MethodPost, articlePath+"/publish", nil))
	require.Eventually(t, func() bool {
		var ready int64
		return ts.DB.Model(&model.KnowledgeArticle{}).Where("id=? AND process_status='completed'", fresh).Count(&ready).Error == nil && ready == 1
	}, 10*time.Second, 100*time.Millisecond)
	thread := assertOK(t, ts.doAuth(t, http.MethodPost, threadsPath, map[string]any{"library_id": id}))["data"].(map[string]any)
	endpoint := fmt.Sprintf("%s%s/%d/stream", ts.BaseURL, threadsPath, int64(thread["id"].(float64)))
	sample, err := sampleChatLatency(t.Context(), &http.Client{Timeout: 70 * time.Second}, endpoint, ts.AdminToken, "请检索甲的私库：KEY_OWNER_ONLY 对应的编号是多少？只输出数字。", "kb", "")
	require.NoError(t, err)
	require.Equal(t, "87231", strings.TrimSpace(sample.answer))
	require.Contains(t, strings.Join(sample.kbResults, "\n"), fmt.Sprintf("source: kb_id=%d article_id=%d", id, fresh))
	require.NoError(t, ts.DB.Model(&model.TurboGap{}).Where("kb_id=?", id).Count(&n).Error)
	require.EqualValues(t, 1, n)

}

func TestAPI_ImageReferenceAudit(t *testing.T) {
	ts := startAPIWithAI(t, liveChatAI(t))
	defer ts.close()
	dir := t.TempDir()
	names := []string{"1111111111111111.png", "2222222222222222.png", "3333333333333333.png", "4444444444444444.png", "unrelated.txt"}
	for _, name := range names {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("data"), 0600))
	}
	shared := ts.seedKB(t, "公共图片")
	private := model.KnowledgeBase{Name: "私有", OwnerID: &ts.OperatorID, RAGWorkspaceSlug: "vault"}
	require.NoError(t, ts.DB.Create(&private).Error)
	articles := []model.KnowledgeArticle{
		{KBID: shared, Title: "在线", Content: "![](image/" + names[0] + ")", Status: model.ArticleStatusPublished},
		{KBID: private.ID, Title: "草稿", Content: "![](/api/v1/public/images/" + names[1] + ")", Status: model.ArticleStatusDraft},
	}
	require.NoError(t, ts.DB.Create(&articles).Error)
	require.NoError(t, ts.DB.Create(&model.ArticleRevision{ArticleID: articles[0].ID, Version: 1, Content: "![](image/" + names[2] + ")", Evidence: []byte("[]")}).Error)
	count, err := knowledge.NewKnowledgeRepo(ts.DB).CountUnreferencedImages(t.Context(), dir)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	for _, name := range names {
		require.FileExists(t, filepath.Join(dir, name))
	}
}

func TestAPI_KBDeletionRollback(t *testing.T) {
	ts := startAPIWithAI(t, liveChatAI(t))
	defer ts.close()
	ctx := agent.WithUserID(t.Context(), ts.AdminID)
	repo := knowledge.NewKnowledgeRepo(ts.DB)
	id := ts.seedKB(t, "删除回滚")
	kb, err := repo.FindKBByID(ctx, id)
	require.NoError(t, err)
	article := model.KnowledgeArticle{KBID: id, Title: "原文", Content: "保留", Status: model.ArticleStatusPublished, ProcessStatus: "completed"}
	require.NoError(t, ts.DB.Create(&article).Error)
	require.NoError(t, ts.DB.Create(&model.KnowledgeChunk{ArticleID: article.ID, KBID: id, Content: article.Content}).Error)
	require.NoError(t, ts.DB.Exec("CREATE TABLE test_kb_guard (kb_id bigint REFERENCES knowledge_bases(id))").Error)
	require.NoError(t, ts.DB.Exec("INSERT INTO test_kb_guard VALUES (?)", id).Error)
	require.Error(t, ts.knowledgeSvc.DeleteKB(ctx, id))
	docs, err := repo.PublishedBM25Documents(ctx, id)
	require.NoError(t, err)
	require.Len(t, docs, 1)
	require.Equal(t, article.Content, docs[0].Content)
	require.NoError(t, ts.DB.Exec("DROP TABLE test_kb_guard").Error)
	require.NoError(t, ts.knowledgeSvc.DeleteKB(ctx, id))
	require.Error(t, repo.UpdateKB(ctx, kb))
	var count int64
	require.NoError(t, ts.DB.Model(&model.KnowledgeBase{}).Where("id=?", id).Count(&count).Error)
	require.Zero(t, count)
}

func TestAPI_LibraryLifecycle(t *testing.T) {
	ts := startAPIWithAI(t, liveChatAI(t))
	defer ts.close()
	const base = "/api/v1/portal/knowledge-bases"
	open := func() int64 {
		return int64(assertOK(t, ts.doAuth(t, "POST", base+"/personal", nil))["data"].(map[string]any)["id"].(float64))
	}
	id := open()
	require.Equal(t, id, open())
	scoped := identity.WithLibrary(agent.WithUserID(t.Context(), ts.AdminID), id)
	require.True(t, agent.LocalKnowledgeOnly(scoped, ""))
	_, err := tools.NewWebSearchTool(nil, time.Second).Call(scoped, `{"query":"private"}`, nil)
	require.ErrorContains(t, err, "联网")
	_, err = tools.NewWebFetchTool(nil, 4096, time.Second).Call(scoped, `{"url":"https://example.org/"}`, nil)
	require.ErrorContains(t, err, "联网")
	repo := knowledge.NewKnowledgeRepo(ts.DB)
	shared := ts.seedKB(t, "普通资料")
	_, err = repo.FindKBByID(scoped, shared)
	require.Error(t, err)
	_, err = repo.FindKBByID(identity.WithLibrary(scoped, 0), id)
	require.Error(t, err)
	endpoint := fmt.Sprintf("%s/%d", base, id)
	require.NotEqual(t, float64(0), parseBody(t, ts.doOperator(t, "POST", threadsPath, map[string]any{"library_id": id}))["code"])
	assertOK(t, ts.doAuth(t, "POST", endpoint+"/notes", map[string]string{"title": "私有笔记", "content": "个人库原文 PRIVATE_NOTE_1818"}))
	var count int64
	require.NoError(t, ts.DB.Table("knowledge_chunks").Where("kb_id=? AND article_id>0", id).Count(&count).Error)
	require.Positive(t, count)
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	part, err := form.CreateFormFile("file", "private.txt")
	require.NoError(t, err)
	_, err = part.Write([]byte("private attachment"))
	require.NoError(t, err)
	require.NoError(t, form.Close())
	var privateArticle model.KnowledgeArticle
	require.NoError(t, ts.DB.Where("kb_id=?", id).First(&privateArticle).Error)
	denied, err := http.NewRequest("POST", fmt.Sprintf("%s/api/v1/admin/files/upload?article_id=%d", ts.BaseURL, privateArticle.ID), bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)
	denied.Header.Set("Content-Type", form.FormDataContentType())
	denied.Header.Set("Authorization", "Bearer "+ts.AdminToken)
	rejected, err := http.DefaultClient.Do(denied)
	require.NoError(t, err)
	require.NotEqual(t, float64(0), parseBody(t, rejected)["code"])
	req, err := http.NewRequest("POST", ts.BaseURL+endpoint+"/assets", &buf)
	require.NoError(t, err)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+ts.AdminToken)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	key := assertOK(t, res)["data"].(map[string]any)["id"].(string)
	download := endpoint + "/assets/" + key
	require.NotEqual(t, float64(0), parseBody(t, ts.doOperator(t, "GET", download, nil))["code"])
	res = ts.doAuth(t, "GET", download, nil)
	data, err := io.ReadAll(res.Body)
	res.Body.Close()
	require.NoError(t, err)
	require.Equal(t, "private attachment", string(data))
	require.Equal(t, "private, no-store", res.Header.Get("Cache-Control"))
	role := model.Role{Name: "vault-test-team", Permissions: []byte("[]")}
	require.NoError(t, ts.DB.Create(&role).Error)
	member := model.UserRole{UserID: ts.OperatorID, RoleID: role.ID}
	require.NoError(t, ts.DB.Create(&[]model.UserRole{{UserID: ts.AdminID, RoleID: role.ID}, member}).Error)
	assertOK(t, ts.doAuth(t, "POST", "/api/v1/admin/knowledge-bases", map[string]any{"name": "组织库", "organization_id": role.ID}))
	var group model.KnowledgeBase
	require.NoError(t, ts.DB.Where("organization_id=?", role.ID).First(&group).Error)
	thread := assertOK(t, ts.doOperator(t, "POST", threadsPath, map[string]any{"library_id": group.ID, "title": "group-hidden"}))["data"].(map[string]any)
	require.Equal(t, float64(group.ID), thread["library_id"])
	detail := fmt.Sprintf("%s/%d", threadsPath, int64(thread["id"].(float64)))
	assertOK(t, ts.doOperator(t, "GET", detail, nil))
	require.NoError(t, ts.DB.Delete(&member).Error)
	require.NotEqual(t, float64(0), parseBody(t, ts.doOperator(t, "GET", detail, nil))["code"])
	require.NotContains(t, fmt.Sprint(assertOK(t, ts.doOperator(t, "GET", threadsPath, nil))), "group-hidden")
	cfg := knowledge.VaultConfig{Root: t.TempDir(), UserID: ts.AdminID, KBID: id, Write: true}
	file := filepath.Join(cfg.Root, "test.md")
	local := func(body string) { require.NoError(t, os.WriteFile(file, []byte(body), 0600)) }
	syncVault := func() error { return ts.knowledgeSvc.SyncVault(t.Context(), cfg) }
	local("---\ntags: []\n---\n# Hello")
	require.NoError(t, syncVault())
	var exported model.VaultLink
	require.NoError(t, ts.DB.Where("kb_id=? AND path LIKE ?", id, "Cognik-%").First(&exported).Error)
	require.NotEmpty(t, exported.Hash)
	require.NoError(t, os.Remove(filepath.Join(cfg.Root, exported.Path)))
	require.Error(t, syncVault())
	require.NoFileExists(t, filepath.Join(cfg.Root, exported.Path))
	require.NoError(t, ts.DB.Model(&exported).Update("hash", "").Error)
	require.NoError(t, syncVault())
	require.FileExists(t, filepath.Join(cfg.Root, exported.Path))
	local("local revision")
	require.NoError(t, syncVault())
	var a model.KnowledgeArticle
	require.NoError(t, ts.DB.Where("kb_id=? AND title=?", id, "test").First(&a).Error)
	require.Equal(t, "local revision", a.Content)
	note := fmt.Sprintf("%s/notes/%d", endpoint, a.ID)
	remote := func(body string) {
		req := map[string]any{"version": a.ProcessingVersion, "content": body}
		updated := assertOK(t, ts.doAuth(t, "PUT", note, req))["data"].(map[string]any)
		a.ProcessingVersion = int64(updated["version"].(float64))
		require.NotEqual(t, float64(0), parseBody(t, ts.doAuth(t, "PUT", note, req))["code"])
	}
	remote("remote revision")
	require.NoError(t, syncVault())
	data, err = os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "remote revision", string(data))
	local("local conflict")
	remote("remote conflict")
	require.Error(t, syncVault())
	data, err = os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "local conflict", string(data))
	require.NoError(t, ts.DB.First(&a, a.ID).Error)
	require.Equal(t, "remote conflict", a.Content)
	local(a.Content)
	require.NoError(t, syncVault())
	cfg.UserID = ts.OperatorID
	require.Error(t, syncVault())
}
