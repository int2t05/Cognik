//go:build integration

package integration_test

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"cognik/internal/domain/knowledge"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/database"
	"cognik/internal/infra/storage"
	"cognik/internal/parser"
	"cognik/internal/rag"
	"cognik/internal/shared/model"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const recoveryBucket = "cognik-documents"

func recoveryStorage(t *testing.T, denied bool) (*minio.Client, *storage.MinIOClient) {
	t.Helper()
	endpoint := os.Getenv("COGNIK_RECOVERY_MINIO")
	require.True(t, strings.HasPrefix(endpoint, "127.0.0.1:"))
	require.True(t, strings.HasPrefix(apiDatabaseConfig().DBName, "cognik_recovery_"))
	secret := os.Getenv("MINIO_ROOT_PASSWORD")
	require.NotEmpty(t, secret)
	if denied {
		secret += "-invalid"
	}
	client, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(os.Getenv("MINIO_ROOT_USER"), secret, ""), Region: "us-east-1"})
	require.NoError(t, err)
	sc, err := storage.NewMinIOClient(client)
	require.NoError(t, err)
	return client, sc
}

// 分别在上传后和发布提交后退出，跳过 defer 与正常清理。
func TestRevisionUploadChild(t *testing.T) {
	value := os.Getenv("COGNIK_REVISION_CHILD_ID")
	if value == "" {
		t.Skip("仅用于修订中断演练")
	}
	id, err := strconv.ParseInt(value, 10, 64)
	require.NoError(t, err)
	_, sc := recoveryStorage(t, false)
	db, err := database.Init(apiDatabaseConfig())
	require.NoError(t, err)
	repo := knowledge.NewKnowledgeRepo(db)
	article, err := repo.FindArticleByID(t.Context(), id)
	require.NoError(t, err)
	vectors, err := adapter.NewPgvectorStore(db)
	require.NoError(t, err)
	embed := rag.NewEmbedder(fixtureEmbedding{}, 20)
	processor := rag.NewProcessor(parser.NewParser(), rag.NewChunker(500, 100), embed, vectors, sc, 1)
	kb := knowledge.NewKnowledgeService(repo, knowledge.WithStorage(sc), knowledge.WithProcessor(processor),
		knowledge.WithVectorStore(vectors), knowledge.WithDefaultEmbeddingModel(embed.DefaultModel()),
		knowledge.WithOnKBChanged(func(int64) { os.Exit(44) }))
	err = kb.PublishRevision(t.Context(), article, "中断演练的候选正文", func(*gorm.DB) error {
		if os.Getenv("COGNIK_REVISION_EXIT") == "before" {
			os.Exit(43)
		}
		return nil
	})
	t.Fatalf("未到达中断点: %v", err)
}

func TestAPI_RevisionMinIORecovery(t *testing.T) {
	if os.Getenv("COGNIK_RECOVERY_MINIO") == "" {
		t.Skip("仅在独立的空 MinIO 实例上运行")
	}
	client, sc := recoveryStorage(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	// 只允许创建新桶，防止写入已有对象。
	require.NoError(t, client.MakeBucket(ctx, recoveryBucket, minio.MakeBucketOptions{}))
	ts := startAPITestServer(t)
	defer ts.close()
	kbID := ts.seedKB(t, "revision-recovery")
	id := ts.seedArticle(t, kbID, "中断恢复", "在线正文")
	key := "kb-" + strconv.FormatInt(kbID, 10) + "/published/article-" + strconv.FormatInt(id, 10) + "-da3c63d6-e605-41a5-b335-d6f8a9fbc0f3.md"
	require.NoError(t, sc.UploadFile(ctx, recoveryBucket, path.Dir(key), path.Base(key), strings.NewReader("online"), 6, "text/markdown"))
	require.NoError(t, ts.DB.Model(&model.KnowledgeArticle{}).Where("id=?", id).Updates(map[string]any{
		"minio_path": recoveryBucket + "/" + key, "status": model.ArticleStatusPublished, "process_status": "completed",
	}).Error)
	crash := func(stage string, code int) {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRevisionUploadChild$", "-test.timeout=25s")
		cmd.Env = append(os.Environ(), "COGNIK_REVISION_CHILD_ID="+strconv.FormatInt(id, 10), "COGNIK_REVISION_EXIT="+stage)
		output, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, code, exit.ExitCode(), "%s", output)
	}
	crash("before", 43)
	var job model.RevisionFileCleanup
	require.NoError(t, ts.DB.Where("article_id=?", id).Take(&job).Error)
	require.NotEqual(t, key, job.Path)
	stat := func(key string) error {
		_, err := client.StatObject(ctx, recoveryBucket, key, minio.StatObjectOptions{})
		return err
	}
	require.NoError(t, stat(job.Path))
	repo := knowledge.NewKnowledgeRepo(ts.DB)
	kb := knowledge.NewKnowledgeService(repo, knowledge.WithStorage(sc))
	found, err := kb.CleanupOneRevisionFile(ctx)
	require.NoError(t, err)
	require.False(t, found)
	due := func() {
		require.NoError(t, ts.DB.Model(&job).UpdateColumn("ready_at", gorm.Expr("now()-interval '1 second'")).Error)
	}
	due()
	_, denied := recoveryStorage(t, true)
	failed := knowledge.NewKnowledgeService(repo, knowledge.WithStorage(denied))
	found, err = failed.CleanupOneRevisionFile(ctx)
	require.True(t, found)
	var response minio.ErrorResponse
	require.ErrorAs(t, err, &response)
	require.Equal(t, 403, response.StatusCode)
	require.NoError(t, stat(job.Path))
	var delay float64
	require.NoError(t, ts.DB.Raw("SELECT EXTRACT(EPOCH FROM ready_at-now()) FROM revision_file_cleanups WHERE path=?", job.Path).Scan(&delay).Error)
	require.InDelta(t, 600, delay, 10)
	due()
	found, err = kb.CleanupOneRevisionFile(ctx)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "NoSuchKey", minio.ToErrorResponse(stat(job.Path)).Code)
	require.NoError(t, stat(key))
	current, err := repo.FindArticleByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, recoveryBucket+"/"+key, current.MinioPath)
	require.Equal(t, "在线正文", current.Content)
	crash("after", 44)
	job = model.RevisionFileCleanup{}
	require.NoError(t, ts.DB.Where("article_id=?", id).Take(&job).Error)
	require.Equal(t, key, job.Path)
	require.NoError(t, stat(key))
	updated, err := repo.FindArticleByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, current.ProcessingVersion+1, updated.ProcessingVersion)
	require.Equal(t, "中断演练的候选正文", updated.Content)
	due()
	found, err = kb.CleanupOneRevisionFile(ctx)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "NoSuchKey", minio.ToErrorResponse(stat(key)).Code)
	active := strings.TrimPrefix(updated.MinioPath, recoveryBucket+"/")
	file, err := sc.DownloadFile(ctx, recoveryBucket, path.Dir(active), path.Base(active))
	require.NoError(t, err)
	defer file.Close()
	data, err := io.ReadAll(file)
	require.NoError(t, err)
	require.Contains(t, string(data), updated.Content)
	found, err = kb.CleanupOneRevisionFile(ctx)
	require.NoError(t, err)
	require.False(t, found)
}
