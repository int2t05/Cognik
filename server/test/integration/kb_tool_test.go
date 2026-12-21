//go:build integration

// 知识工具通过真实权限表、文本索引与文件存储验证问答边界。
package integration_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/tools"
	"cognik/internal/domain/knowledge"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/storage"
	"cognik/internal/parser"
	"cognik/internal/rag"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/identity"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 只初始化数据库，避免启动聊天模型与后台调研任务。
func knowledgeToolDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := openIntegrationDB(t, apiDatabaseConfig())
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	return db
}

func TestKBSourceLookupScope(t *testing.T) {
	db := knowledgeToolDB(t)
	bases := []model.KnowledgeBase{{Name: "当前库", RAGWorkspaceSlug: "current", TextOnly: true}, {Name: "其他库", RAGWorkspaceSlug: "other", TextOnly: true}}
	require.NoError(t, db.Create(&bases).Error)
	current, other := bases[0].ID, bases[1].ID
	svc := knowledge.NewKnowledgeService(knowledge.NewKnowledgeRepo(db))
	tool := tools.NewKBTool(tools.NewKBStoreImpl(nil, nil, nil, svc, 0, nil))
	ctx := identity.WithLibrary(agent.WithUserID(t.Context(), 1), current)
	add := func(kb int64, title, path string, status int16) int64 {
		t.Helper()
		a := model.KnowledgeArticle{KBID: kb, Title: title, Content: "说明\n\n## 来源\n- [1] <https://example.org/" + path + ">", Status: status}
		require.NoError(t, db.Create(&a).Error)
		return a.ID
	}
	query := func(kb int64) string {
		return fmt.Sprintf(`{"action":"search","kb_id":%d,"query":"《手册》来源[1]网址"}`, kb)
	}
	check := func(want string) {
		t.Helper()
		got, err := tool.Call(ctx, query(current), nil)
		require.NoError(t, err)
		require.True(t, strings.HasSuffix(got, "\nsource_answer: "+want), got)
	}
	add(other, "手册", "other", model.ArticleStatusPublished)
	_, err := tool.Call(ctx, query(other), nil)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	add(current, "手册补充", "extra", model.ArticleStatusPublished)
	const missing = "指定知识库中没有已发布的同名文章。"
	check(missing)
	id := add(current, "手册", "current", model.ArticleStatusPublished)
	check("https://example.org/current")
	next := add(current, "手册", "next", model.ArticleStatusPublished)
	check("同名文章不止一篇，无法确定来源。")
	require.NoError(t, svc.Disable(ctx, id, 1))
	check("https://example.org/next")
	require.NoError(t, svc.Disable(ctx, next, 1))
	add(current, "手册", "draft", model.ArticleStatusDraft)
	check(missing)
}

// 对话写回只能生成草稿，审核发布后按库读取，在线修订后只返回新版。
func TestKBToolRequiresReview(t *testing.T) {
	db := knowledgeToolDB(t)
	base := model.KnowledgeBase{Name: "调研库", RAGWorkspaceSlug: "research", TextOnly: true}
	other := model.KnowledgeBase{Name: "其他库", RAGWorkspaceSlug: "other", TextOnly: true}
	require.NoError(t, db.Create(&base).Error)
	require.NoError(t, db.Create(&other).Error)
	files, err := storage.NewLocalStorageClient(t.TempDir(), "cognik-documents")
	require.NoError(t, err)
	vectors, err := adapter.NewPgvectorStore(db)
	require.NoError(t, err)
	chunker, embedder := rag.NewChunker(500, 100), rag.NewEmbedder(nil, 20)
	processor := rag.NewProcessor(parser.NewParser(), chunker, embedder, vectors, files, 1)
	t.Cleanup(processor.Stop)
	repo := knowledge.NewKnowledgeRepo(db)
	service := knowledge.NewKnowledgeService(repo, knowledge.WithStorage(files), knowledge.WithChunker(chunker),
		knowledge.WithEmbedder(embedder), knowledge.WithVectorStore(vectors), knowledge.WithProcessor(processor))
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
		return tool.Call(ctx, fmt.Sprintf(
			`{"action":%q,"kb_id":%d,"article_id":%d}`, action, kbID, article.ID), nil)
	}
	_, err = call("get", base.ID)
	require.ErrorContains(t, err, "没有该已发布文章")
	for _, action := range []string{"update", "delete"} {
		_, err := call(action, base.ID)
		require.ErrorContains(t, err, "unknown action")
	}

	require.ErrorContains(t, service.Publish(ctx, article.ID, 1), "仅已审核通过的文章可发布")
	require.NoError(t, service.SubmitReview(ctx, article.ID, 1))
	require.NoError(t, service.Review(agent.WithUserID(t.Context(), 2), article.ID, 2, request.ReviewRequest{Approved: true}))
	_, err = call("get", base.ID)
	require.ErrorContains(t, err, "没有该已发布文章")
	require.NoError(t, service.Publish(ctx, article.ID, 1))
	_, err = call("get", other.ID)
	require.ErrorContains(t, err, "没有该已发布文章")
	result, err = call("get", base.ID)
	require.NoError(t, err)
	require.Contains(t, result, article.Content)

	require.Eventually(t, func() bool {
		a, err := repo.FindArticleByID(ctx, article.ID)
		return err == nil && a.ProcessStatus == "completed" && strings.Contains(a.MinioPath, "/published/")
	}, 5*time.Second, 20*time.Millisecond)
	published, err := repo.FindArticleByID(ctx, article.ID)
	require.NoError(t, err)
	require.NoError(t, service.PublishRevision(ctx, published, "修订后的正文", func(tx *gorm.DB) error {
		_, err := knowledge.NewKnowledgeRepo(tx).FindArticleByID(ctx, article.ID)
		return err
	}))
	result, err = call("get", base.ID)
	require.NoError(t, err)
	require.Contains(t, result, "修订后的正文")
	require.NotContains(t, result, article.Content)
}
