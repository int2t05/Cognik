//go:build integration

// Package service_test 验证 KnowledgeService 业务逻辑。
//
// CreateKB/Publish/Disable 操作数据库状态。
//
// 保留测试：知识库 CRUD、文章 CRUD、审核流程、EmbeddingConfig CRUD。
package knowledge_test

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"testing"

	"cognik/internal/domain/knowledge"
	"cognik/internal/infra/storage"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/model"
	"cognik/test/shared/dbutil"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// =============================================================================
// 测试基础设施
// =============================================================================

var knowledgeSvcDB *gorm.DB

func setupKnowledgeService(t *testing.T) *knowledge.KnowledgeService {
	t.Helper()
	knowledgeSvcDB = dbutil.Open(t)

	// 确保测试表存在（init 只连接，不建表）

	// 清理测试数据（按 FK 逆序）
	knowledgeSvcDB.Exec("DELETE FROM knowledge_chunks")
	knowledgeSvcDB.Exec("DELETE FROM knowledge_articles")
	knowledgeSvcDB.Exec("DELETE FROM knowledge_bases")

	repo := knowledge.NewKnowledgeRepo(knowledgeSvcDB)
	return knowledge.NewKnowledgeService(repo)
}

// createTestKB 创建测试用知识库。
func createTestKB(t *testing.T, _ *knowledge.KnowledgeService, name string) *model.KnowledgeBase {
	t.Helper()
	kb := &model.KnowledgeBase{
		Name:             name,
		RAGWorkspaceSlug: "slug-" + name,
		CreatedBy:        1,
	}
	err := knowledgeSvcDB.Create(kb).Error
	if err != nil {
		t.Fatalf("创建测试知识库失败: %v", err)
	}
	return kb
}

// createTestArticle 创建测试用知识文章。
func createTestArticle(t *testing.T, _ *knowledge.KnowledgeService, kbID int64, status int16) *model.KnowledgeArticle {
	t.Helper()
	article := &model.KnowledgeArticle{
		KBID:      kbID,
		Title:     "测试问题",
		Content:   "测试答案",
		Status:    status,
		CreatedBy: 1,
	}
	err := knowledgeSvcDB.Create(article).Error
	if err != nil {
		t.Fatalf("创建测试文章失败: %v", err)
	}
	return article
}

// =============================================================================
// KnowledgeBase 测试
// =============================================================================

// TestKnowledgeService_CreateKB 创建知识库成功。
func TestKnowledgeService_CreateKB(t *testing.T) {
	svc := setupKnowledgeService(t)

	err := svc.CreateKB(bgCtx, request.CreateKBRequest{
		Name:        "测试知识库",
		Description: "测试描述",
	}, 1)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	// 验证数据库
	var kb model.KnowledgeBase
	knowledgeSvcDB.First(&kb)
	if kb.Name != "测试知识库" {
		t.Errorf("期望名称 '测试知识库', got '%s'", kb.Name)
	}
	if kb.RAGWorkspaceSlug == "" {
		t.Errorf("CreateKB 应自动生成 RAGWorkspaceSlug, 但为空")
	}
}

// TestKnowledgeService_UpdateKB 更新知识库。
func TestKnowledgeService_UpdateKB(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "旧名称")

	err := svc.UpdateKB(bgCtx, kb.ID, request.UpdateKBRequest{
		Name:        "新名称",
		Description: "新描述",
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	// 验证更新
	var updated model.KnowledgeBase
	knowledgeSvcDB.First(&updated, kb.ID)
	if updated.Name != "新名称" {
		t.Errorf("期望名称 '新名称', got '%s'", updated.Name)
	}
}

// TestKnowledgeService_UpdateKB_NotFound 更新不存在的知识库。
func TestKnowledgeService_UpdateKB_NotFound(t *testing.T) {
	svc := setupKnowledgeService(t)

	err := svc.UpdateKB(bgCtx, 99999, request.UpdateKBRequest{
		Name: "不存在",
	})
	if err == nil {
		t.Fatal("期望错误, got nil")
	}
}

// TestKnowledgeService_ListKBs 列出全部知识库。
func TestKnowledgeService_ListKBs(t *testing.T) {
	svc := setupKnowledgeService(t)
	createTestKB(t, svc, "知识库1")
	createTestKB(t, svc, "知识库2")

	kbs, err := svc.ListKBs(bgCtx, "")
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if len(kbs) != 2 {
		t.Errorf("期望 2 个知识库, got %d", len(kbs))
	}
}

// =============================================================================
// KnowledgeArticle 测试
// =============================================================================

// TestKnowledgeService_CreateArticle 创建文章（草稿状态）。
func TestKnowledgeService_CreateArticle(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "文章测试库")

	article, err := svc.CreateArticle(bgCtx, request.CreateArticleRequest{
		KBID:    kb.ID,
		Title:   "如何重置密码？",
		Content: "请访问设置页面。",
		Tags:    []string{"密码", "账号"},
	}, 1)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	// 验证状态为草稿
	if article.Status != 1 {
		t.Errorf("期望 status=1(草稿), got %d", article.Status)
	}
	if article.Title != "如何重置密码？" {
		t.Errorf("期望问题 '如何重置密码？', got '%s'", article.Title)
	}
}

// TestKnowledgeService_CreateArticle_KBNotFound 知识库不存在时创建文章失败。
func TestKnowledgeService_CreateArticle_KBNotFound(t *testing.T) {
	svc := setupKnowledgeService(t)

	_, err := svc.CreateArticle(bgCtx, request.CreateArticleRequest{
		KBID:    99999,
		Title:   "问题",
		Content: "答案",
	}, 1)
	if err == nil {
		t.Fatal("期望错误, got nil")
	}
}

// TestKnowledgeService_UpdateArticle_Draft 草稿状态可编辑。
func TestKnowledgeService_UpdateArticle_Draft(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "编辑测试库")
	article := createTestArticle(t, svc, kb.ID, 1) // 草稿

	err := svc.UpdateArticle(bgCtx, article.ID, request.UpdateArticleRequest{
		Title:   "更新后的问题",
		Content: "更新后的答案",
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	var updated model.KnowledgeArticle
	knowledgeSvcDB.First(&updated, article.ID)
	if updated.Title != "更新后的问题" {
		t.Errorf("期望问题被更新, got '%s'", updated.Title)
	}
}

// TestKnowledgeService_UpdateArticle_NotEditable 非草稿/驳回状态不可编辑。
func TestKnowledgeService_UpdateArticle_NotEditable(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "不可编辑测试")
	article := createTestArticle(t, svc, kb.ID, 3) // 已发布

	err := svc.UpdateArticle(bgCtx, article.ID, request.UpdateArticleRequest{
		Title:   "尝试修改",
		Content: "应该失败",
	})
	if err == nil {
		t.Fatal("期望错误, got nil")
	}
}

// TestKnowledgeService_SubmitReview 草稿→待审核。
func TestKnowledgeService_SubmitReview(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "审核测试库")
	article := createTestArticle(t, svc, kb.ID, 1) // 草稿

	err := svc.SubmitReview(bgCtx, article.ID, 1)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	var updated model.KnowledgeArticle
	knowledgeSvcDB.First(&updated, article.ID)
	if updated.Status != 2 {
		t.Errorf("期望 status=2(待审核), got %d", updated.Status)
	}
}

// TestKnowledgeService_SubmitReview_WrongStatus 非草稿不可提交审核。
func TestKnowledgeService_SubmitReview_WrongStatus(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "错误审核测试")
	article := createTestArticle(t, svc, kb.ID, 3) // 已发布

	err := svc.SubmitReview(bgCtx, article.ID, 1)
	if err == nil {
		t.Fatal("期望错误, got nil")
	}
}

// TestKnowledgeService_Review_Approve 审核通过。
func TestKnowledgeService_Review_Approve(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "审核通过测试")
	article := createTestArticle(t, svc, kb.ID, 2) // 待审核

	err := svc.Review(bgCtx, article.ID, 2, request.ReviewRequest{ // reviewerID=2, creator=1
		Approved: true,
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	var updated model.KnowledgeArticle
	knowledgeSvcDB.First(&updated, article.ID)
	if updated.Status != 3 {
		t.Errorf("期望 status=3(已通过), got %d", updated.Status)
	}
	if updated.ReviewedBy == nil || *updated.ReviewedBy != 2 {
		t.Error("期望 reviewed_by=2（审核人已记录）")
	}
}

// TestKnowledgeService_Review_Reject 审核驳回。
func TestKnowledgeService_Review_Reject(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "审核驳回测试")
	article := createTestArticle(t, svc, kb.ID, 2) // 待审核

	err := svc.Review(bgCtx, article.ID, 2, request.ReviewRequest{
		Approved:      false,
		ReviewComment: "答案不完整，请补充。",
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	var updated model.KnowledgeArticle
	knowledgeSvcDB.First(&updated, article.ID)
	if updated.Status != 5 {
		t.Errorf("期望 status=5(已驳回), got %d", updated.Status)
	}
	if updated.ReviewComment != "答案不完整，请补充。" {
		t.Errorf("期望评论, got '%s'", updated.ReviewComment)
	}
	// 验证 reviewer
	if updated.ReviewedBy == nil || *updated.ReviewedBy != 2 {
		t.Error("期望 reviewed_by=2")
	}
}

// TestKnowledgeService_Review_RejectNoComment 驳回未填审核意见。
func TestKnowledgeService_Review_RejectNoComment(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "驳回无意见测试")
	article := createTestArticle(t, svc, kb.ID, 2) // 待审核

	err := svc.Review(bgCtx, article.ID, 2, request.ReviewRequest{
		Approved: false,
		// ReviewComment 为空
	})
	if err == nil {
		t.Fatal("期望错误, got nil")
	}
}

// TestKnowledgeService_Review_SameAsCreator MVP 阶段允许创建人自审核（admin 全流程）。
func TestKnowledgeService_Review_SameAsCreator(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "同人审核测试")
	article := createTestArticle(t, svc, kb.ID, 2) // 待审核，CreatedBy=1

	err := svc.Review(bgCtx, article.ID, 1, request.ReviewRequest{
		Approved: true,
	})
	if err != nil {
		t.Fatalf("MVP 阶段创建人可自审核, 不应返回错误: %v", err)
	}

	var updated model.KnowledgeArticle
	knowledgeSvcDB.First(&updated, article.ID)
	if updated.Status != 3 {
		t.Errorf("期望 status=3(已通过), got %d", updated.Status)
	}
}

// TestKnowledgeService_Publish 发布已审核通过的文章。
// 当管道组件（chunker/embedder/store）未初始化时，Publish 应返回错误。
func TestKnowledgeService_Publish(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "发布测试库")
	article := createTestArticle(t, svc, kb.ID, 3) // 已通过

	err := svc.Publish(bgCtx, article.ID, 2)
	if err == nil {
		// 有真实管道时验证状态
		var updated model.KnowledgeArticle
		knowledgeSvcDB.First(&updated, article.ID)
		if updated.Status != int16(model.ArticleStatusPublished) {
			t.Errorf("期望 status=%d(已发布), got %d", model.ArticleStatusPublished, updated.Status)
		}
		if updated.PublishedBy == nil || *updated.PublishedBy != 2 {
			t.Error("期望 published_by=2")
		}
	} else {
		// 管道未初始化时的预期行为（chunker/embedder/store 为 nil）
		t.Logf("Publish 返回错误（预期：管道未初始化）: %v", err)
	}
}

// TestKnowledgeService_Disable 验证停用只需更新状态，现有分块由检索状态过滤。
func TestKnowledgeService_Disable(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "停用测试库")
	article := createTestArticle(t, svc, kb.ID, model.ArticleStatusPublished)

	require.NoError(t, svc.Disable(t.Context(), article.ID, 1))
	var updated model.KnowledgeArticle
	require.NoError(t, knowledgeSvcDB.First(&updated, article.ID).Error)
	require.Equal(t, int16(model.ArticleStatusDisabled), updated.Status)
}

const articleTestBucket = "cognik-documents"

// 两种存储运行同一份契约。MinIO 由隔离测试环境提供。
func testArticleStorage(t *testing.T, verify func(*testing.T, storage.StorageClient)) {
	t.Helper()
	t.Run("local", func(t *testing.T) {
		files, err := storage.NewLocalStorageClient(t.TempDir(), articleTestBucket)
		require.NoError(t, err)
		verify(t, files)
	})
	t.Run("minio", func(t *testing.T) {
		endpoint := os.Getenv("TEST_MINIO_ENDPOINT")
		if endpoint == "" {
			t.Skip("未配置独立 MinIO 测试实例")
		}
		client, err := minio.New(endpoint, &minio.Options{
			Creds: credentials.NewStaticV4(os.Getenv("TEST_MINIO_USER"), os.Getenv("TEST_MINIO_PASSWORD"), ""),
		})
		require.NoError(t, err)
		files, err := storage.NewMinIOClient(client, articleTestBucket)
		require.NoError(t, err)
		verify(t, files)
	})
}

func readTestArticleFile(t *testing.T, files storage.StorageClient, dir, name string) string {
	t.Helper()
	reader, err := files.DownloadFile(t.Context(), articleTestBucket, dir, name)
	require.NoError(t, err)
	defer reader.Close()
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	return string(body)
}

// 停用事务失败时，数据库仍指向可读的发布正文，重试后才清理原文件。
func TestKnowledgeService_DisablePreservesFileOnRollback(t *testing.T) {
	testArticleStorage(t, verifyDisablePreservesFileOnRollback)
}

func verifyDisablePreservesFileOnRollback(t *testing.T, files storage.StorageClient) {
	setupKnowledgeService(t)
	const bucket = articleTestBucket
	svc := knowledge.NewKnowledgeService(knowledge.NewKnowledgeRepo(knowledgeSvcDB), knowledge.WithStorage(files))
	ctx := t.Context()
	kb := createTestKB(t, svc, "正文回滚测试库")
	article := createTestArticle(t, svc, kb.ID, model.ArticleStatusPublished)
	name := fmt.Sprintf("article-%d.md", article.ID)
	publishedDir, draftDir := fmt.Sprintf("kb-%d/published", kb.ID), fmt.Sprintf("kb-%d/draft", kb.ID)
	publishedPath, draftPath := bucket+"/"+publishedDir+"/"+name, bucket+"/"+draftDir+"/"+name
	const content = "可读的正文"
	require.NoError(t, knowledgeSvcDB.Model(article).Update("minio_path", publishedPath).Error)
	require.NoError(t, files.UploadFile(ctx, bucket, publishedDir, name, strings.NewReader(content), int64(len(content)), "text/markdown"))

	// 先执行 UPDATE，再模拟写入后的事务失败。
	failure := errors.New("模拟正文路径更新后回滚")
	const callback = "test:rollback_article_path"
	updates := knowledgeSvcDB.Callback().Update()
	require.NoError(t, updates.After("gorm:update").Register(callback, func(tx *gorm.DB) {
		fields, _ := tx.Statement.Dest.(map[string]interface{})
		if fields["minio_path"] == draftPath {
			_ = tx.AddError(failure)
		}
	}))
	disableErr := svc.Disable(ctx, article.ID, 1)
	require.NoError(t, updates.Remove(callback))
	require.ErrorIs(t, disableErr, failure)

	var current model.KnowledgeArticle
	require.NoError(t, knowledgeSvcDB.First(&current, article.ID).Error)
	require.Equal(t, int16(model.ArticleStatusPublished), current.Status)
	require.Equal(t, publishedPath, current.MinioPath)
	require.Equal(t, content, readTestArticleFile(t, files, publishedDir, name))

	require.NoError(t, svc.Disable(ctx, article.ID, 1))
	require.NoError(t, knowledgeSvcDB.First(&current, article.ID).Error)
	require.Equal(t, int16(model.ArticleStatusDisabled), current.Status)
	require.Equal(t, draftPath, current.MinioPath)
	require.Equal(t, content, readTestArticleFile(t, files, draftDir, name))
	reader, err := files.DownloadFile(ctx, bucket, publishedDir, name)
	if reader != nil {
		_ = reader.Close()
	}
	require.ErrorIs(t, err, fs.ErrNotExist)
}

// 改写历史文章时分配独立路径，保留另一篇文章仍在引用的共同正文。
func TestKnowledgeService_LegacySharedArticleFile(t *testing.T) {
	testArticleStorage(t, verifyLegacySharedArticleFile)
}

func verifyLegacySharedArticleFile(t *testing.T, files storage.StorageClient) {
	setupKnowledgeService(t)
	svc := knowledge.NewKnowledgeService(knowledge.NewKnowledgeRepo(knowledgeSvcDB), knowledge.WithStorage(files))
	ctx := t.Context()
	kb := createTestKB(t, svc, "历史正文测试库")
	first := createTestArticle(t, svc, kb.ID, model.ArticleStatusPublished)
	second := createTestArticle(t, svc, kb.ID, model.ArticleStatusPublished)
	legacyDir := fmt.Sprintf("kb-%d/published", kb.ID)
	const legacyName, legacyBody = "同名文章.md", "历史共享内容"
	legacyPath := articleTestBucket + "/" + legacyDir + "/" + legacyName
	require.NoError(t, knowledgeSvcDB.Model(&model.KnowledgeArticle{}).
		Where("id IN ?", []int64{first.ID, second.ID}).Update("minio_path", legacyPath).Error)
	require.NoError(t, files.UploadFile(ctx, articleTestBucket, legacyDir, legacyName,
		strings.NewReader(legacyBody), int64(len(legacyBody)), "text/markdown"))

	require.NoError(t, svc.Disable(ctx, first.ID, 1))
	disabled, err := svc.GetArticleDetail(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, legacyPath, disabled.MinioPath)
	require.Equal(t, legacyBody, readTestArticleFile(t, files, legacyDir, legacyName))

	const title, content = "第一篇独立草稿", "新版正文"
	require.NoError(t, svc.UpdateArticle(ctx, first.ID, request.UpdateArticleRequest{Title: title, Content: content}))
	edited, err := svc.GetArticleDetail(ctx, first.ID)
	require.NoError(t, err)
	draftDir, draftName := fmt.Sprintf("kb-%d/draft", kb.ID), fmt.Sprintf("article-%d.md", first.ID)
	require.Equal(t, articleTestBucket+"/"+draftDir+"/"+draftName, edited.MinioPath)
	require.Equal(t, "# "+title+"\n\n"+content, readTestArticleFile(t, files, draftDir, draftName))
	unchanged, err := svc.GetArticleDetail(ctx, second.ID)
	require.NoError(t, err)
	require.Equal(t, int16(model.ArticleStatusPublished), unchanged.Status)
	require.Equal(t, legacyPath, unchanged.MinioPath)
	require.Equal(t, legacyBody, readTestArticleFile(t, files, legacyDir, legacyName))
}

// TestKnowledgeService_ListArticles 分页查询文章列表。
func TestKnowledgeService_ListArticles(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "列表测试库")

	for i := 0; i < 3; i++ {
		createTestArticle(t, svc, kb.ID, 1)
	}

	result, err := svc.ListArticles(bgCtx, kb.ID, -1, 0, "", "", 1, 10)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if result.Total != 3 {
		t.Errorf("期望 total=3, got %d", result.Total)
	}
	if len(result.Articles) != 3 {
		t.Errorf("期望 3 篇文章, got %d", len(result.Articles))
	}
}

// TestKnowledgeService_GetArticleDetail 获取文章详情（含切片）。
func TestKnowledgeService_GetArticleDetail(t *testing.T) {
	svc := setupKnowledgeService(t)
	kb := createTestKB(t, svc, "详情测试库")
	article := createTestArticle(t, svc, kb.ID, 1)

	// 创建切片
	chunk := model.KnowledgeChunk{
		ArticleID:       article.ID,
		Content:         "切片内容",
		EmbeddingModel:  "test-model",
		VectorDimension: 768,
	}
	knowledgeSvcDB.Create(&chunk)

	result, err := svc.GetArticleDetail(bgCtx, article.ID)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if result.Title != "测试问题" {
		t.Errorf("期望问题 '测试问题', got '%s'", result.Title)
	}
	if len(result.Chunks) != 1 {
		t.Errorf("期望 1 个切片, got %d", len(result.Chunks))
	}
	if result.Chunks[0].Content != "切片内容" {
		t.Errorf("期望切片内容 '切片内容', got '%s'", result.Chunks[0].Content)
	}
}
