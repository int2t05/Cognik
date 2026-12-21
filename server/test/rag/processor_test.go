//go:build integration

// Package rag_test 测试文档异步处理管线。
//
// 通过 TEST_DB_* 使用与业务域测试相同的隔离 PostgreSQL / pgvector 环境。
//
//	go test ./test/rag -v -tags=integration -run TestProcessor
package rag_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"cognik/internal/infra/adapter"
	"cognik/internal/parser"
	"cognik/internal/rag"

	"cognik/test/shared/dbutil"

	"github.com/stretchr/testify/require"
)

// =============================================================================
// 辅助函数
// =============================================================================

// ragMustVectorStore 使用共享测试迁移，保留同库中其他套件的表结构。
func ragMustVectorStore(t *testing.T) adapter.VectorStore {
	t.Helper()
	store, err := adapter.NewPgvectorStore(dbutil.Open(t))
	require.NoError(t, err)
	return store
}

// =============================================================================
// Processor 测试
// =============================================================================

// TestProcessor_SingleDocument 验证单个文档的完整处理流程。
func TestProcessor_SingleDocument(t *testing.T) {
	store := ragMustVectorStore(t)
	ctx := context.Background()

	p := parser.NewParser()
	chunker := rag.NewChunker(1000, 200)
	emb := rag.NewEmbedder(&mockEmbeddingClient{dimension: 1536}, 20)

	proc := rag.NewProcessor(p, chunker, emb, store, nil, 2)

	// 准备测试数据
	articleID := int64(99950)
	kbID := int64(1)

	// 清理旧数据
	_ = store.DeleteByArticle(ctx, articleID)

	// 提交任务：模拟文档文本
	task := rag.ProcessTask{
		ArticleID: articleID,
		KBID:      kbID,
		Content:   "VPN 连接失败排查指南。\n\n确认网络连接正常。\n\n重启 VPN 客户端。",
		OnStatusChange: func(articleID int64, status, errMsg string) {
			t.Logf("状态变更: article=%d status=%s", articleID, status)
		},
	}
	proc.Submit(task)

	// 等待处理完成
	time.Sleep(500 * time.Millisecond)
	proc.Stop()

	// 验证：分块已写入
	chunks, err := store.GetChunksByArticle(ctx, articleID)
	if err != nil {
		t.Fatalf("GetChunksByArticle 失败: %v", err)
	}
	if len(chunks) == 0 {
		t.Fatal("处理器应写入至少 1 个分块")
	}
	t.Logf("写入 %d 个分块", len(chunks))

	// 清理
	_ = store.DeleteByArticle(ctx, articleID)
}

// TestProcessor_MultipleDocuments 验证多文档并发处理。
func TestProcessor_MultipleDocuments(t *testing.T) {
	store := ragMustVectorStore(t)
	ctx := context.Background()

	p := parser.NewParser()
	chunker := rag.NewChunker(500, 100)
	emb := rag.NewEmbedder(&mockEmbeddingClient{dimension: 1536}, 20)
	proc := rag.NewProcessor(p, chunker, emb, store, nil, 2)

	baseID := int64(99960)

	// 提交 3 个文档
	for i := 0; i < 3; i++ {
		articleID := baseID + int64(i)
		_ = store.DeleteByArticle(ctx, articleID)

		content := strings.Repeat("运维文档内容片段。", 20)
		task := rag.ProcessTask{
			ArticleID: articleID,
			KBID:      1,
			Content:   content,
		}
		proc.Submit(task)
	}

	time.Sleep(2 * time.Second)
	proc.Stop()

	// 验证所有文档都已处理
	for i := 0; i < 3; i++ {
		articleID := baseID + int64(i)
		chunks, err := store.GetChunksByArticle(ctx, articleID)
		if err != nil {
			t.Errorf("article %d GetChunksByArticle 失败: %v", articleID, err)
			continue
		}
		if len(chunks) == 0 {
			t.Errorf("article %d 应有分块", articleID)
		}
		_ = store.DeleteByArticle(ctx, articleID)
	}
}

type pausedEmbedding struct{ started chan struct{} }

type recordingEmbedding struct{ models chan string }

func (recordingEmbedding) DefaultModel() string { return "model-a" }

func (e recordingEmbedding) Embed(_ context.Context, texts []string, model string) ([][]float32, int, error) {
	e.models <- model
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = make([]float32, 1536)
		vectors[i][0] = 1
	}
	return vectors, 1536, nil
}

type fixedProcessorChunks []string

func (c fixedProcessorChunks) Split(string) []string { return c }

type batchRecordingEmbeddingClient struct{ inputs chan []string }

func (e batchRecordingEmbeddingClient) CreateEmbeddings(_ context.Context, req adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
	e.inputs <- req.Input
	vectors := make([][]float32, len(req.Input))
	for i := range vectors {
		vectors[i] = make([]float32, 1536)
		vectors[i][0] = float32(i + 1)
	}
	return &adapter.EmbeddingResponse{Embeddings: vectors, Dimension: 1536}, nil
}

// 相同正文只提交一次向量化请求输入，原有分块位置和内容都写入数据库。
func TestProcessorDeduplicatesNewChunkEmbeddings(t *testing.T) {
	store := ragMustVectorStore(t)
	const articleID int64 = 99984
	require.NoError(t, store.DeleteByArticle(t.Context(), articleID))
	t.Cleanup(func() { require.NoError(t, store.DeleteByArticle(context.Background(), articleID)) })
	inputs := make(chan []string, 2)
	chunks := fixedProcessorChunks{"重复正文", "独立正文", "重复正文"}
	embedder := rag.NewEmbedder(batchRecordingEmbeddingClient{inputs}, 2)
	proc := rag.NewProcessor(parser.NewParser(), chunks, embedder, store, nil, 1)
	t.Cleanup(proc.Stop)
	for range 2 {
		terminal := make(chan string, 1)
		require.NoError(t, proc.Submit(rag.ProcessTask{
			ArticleID: articleID, KBID: 1, Content: "用于分块的正文", EmbeddingModel: "fixture",
			OnStatusChange: func(_ int64, status, _ string) {
				if status == "completed" || status == "failed" {
					terminal <- status
				}
			},
		}))
		select {
		case status := <-terminal:
			require.Equal(t, "completed", status)
		case <-time.After(3 * time.Second):
			t.Fatal("索引未完成")
		}
	}
	require.Len(t, inputs, 1)
	require.Equal(t, []string{"重复正文", "独立正文"}, <-inputs)
	stored, err := store.GetChunksByArticle(t.Context(), articleID)
	require.NoError(t, err)
	require.Len(t, stored, len(chunks))
	for i, chunk := range stored {
		require.Equal(t, i, chunk.ChunkIndex)
		require.Equal(t, chunks[i], chunk.Content)
	}
	snapshots, err := store.GetChunkSnapshots(t.Context(), articleID)
	require.NoError(t, err)
	require.Len(t, snapshots, len(chunks))
	require.Equal(t, snapshots[0].EmbeddingText, snapshots[2].EmbeddingText)
	require.NotEqual(t, snapshots[0].EmbeddingText, snapshots[1].EmbeddingText)
}

// 相同正文只复用同一模型的向量，换模型时必须重新计算。
func TestProcessorReusesOnlySameModelEmbeddings(t *testing.T) {
	store := ragMustVectorStore(t)
	const articleID = int64(99983)
	require.NoError(t, store.DeleteByArticle(t.Context(), articleID))
	t.Cleanup(func() { require.NoError(t, store.DeleteByArticle(context.Background(), articleID)) })
	embedder := recordingEmbedding{models: make(chan string, 3)}
	proc := rag.NewProcessor(parser.NewParser(), rag.NewChunker(1000, 200), embedder, store, nil, 1)
	t.Cleanup(proc.Stop)
	for _, model := range []string{"", "model-a", "model-b"} {
		terminal := make(chan string, 1)
		require.NoError(t, proc.Submit(rag.ProcessTask{
			ArticleID: articleID, KBID: 1, Content: "相同正文", EmbeddingModel: model,
			OnStatusChange: func(_ int64, status, _ string) {
				if status == "completed" || status == "failed" {
					terminal <- status
				}
			},
		}))
		select {
		case status := <-terminal:
			require.Equal(t, "completed", status)
		case <-time.After(3 * time.Second):
			t.Fatal("索引未完成")
		}
	}
	require.Len(t, embedder.models, 2)
	require.Equal(t, "model-a", <-embedder.models)
	require.Equal(t, "model-b", <-embedder.models)
	chunks, err := store.GetChunkSnapshots(t.Context(), articleID)
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	require.Equal(t, "model-b", chunks[0].EmbeddingModel)
}

func (e pausedEmbedding) Embed(ctx context.Context, _ []string, _ string) ([][]float32, int, error) {
	close(e.started)
	<-ctx.Done()
	return nil, 0, ctx.Err()
}

// 处理中的任务和排队任务都提交恢复状态，排队任务无需读取正文。
func TestProcessor_StopPersistsInterruptedQueue(t *testing.T) {
	emb := pausedEmbedding{started: make(chan struct{})}
	proc := rag.NewProcessor(parser.NewParser(), rag.NewChunker(1000, 200), emb, ragMustVectorStore(t), nil, 1)
	t.Cleanup(proc.Stop)
	const firstID, queuedID = int64(99980), int64(99981)
	interrupted := make(chan int64, 2)
	task := func(id int64) rag.ProcessTask {
		return rag.ProcessTask{
			ArticleID: id, KBID: 1, Content: "本地索引任务。",
			OnInterrupted: func(id int64) { interrupted <- id },
			OnStatusChange: func(articleID int64, status, _ string) {
				if articleID == queuedID || status == "failed" || status == "completed" {
					t.Errorf("关闭期间出现意外状态: %d %s", articleID, status)
				}
			},
		}
	}
	require.NoError(t, proc.Submit(task(firstID)))
	select {
	case <-emb.started:
	case <-time.After(3 * time.Second):
		t.Fatal("首任务没有进入向量化")
	}
	require.NoError(t, proc.Submit(task(queuedID)))
	var stops sync.WaitGroup
	stops.Go(proc.Stop)
	stops.Go(proc.Stop)
	stops.Wait()
	require.Len(t, interrupted, 2)
	require.ElementsMatch(t, []int64{firstID, queuedID}, []int64{<-interrupted, <-interrupted})
	require.ErrorContains(t, proc.Submit(rag.ProcessTask{ArticleID: 99982}), "已关闭")
}
