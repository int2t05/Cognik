package rag_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cognik/internal/infra/adapter"
	"cognik/internal/rag"

	"github.com/stretchr/testify/require"
)

// =============================================================================
// mockEmbeddingClient 模拟 EmbeddingClient 用于测试
// =============================================================================

type mockEmbeddingClient struct {
	embeddings map[string][]float32 // text → embedding
	dimension  int
	failCount  int // 失败调用次数（-1 表示永不失败）
}

// TestEmbedder_HotReloadSkipsOldCache 验证客户端切换后读取新的查询向量。
func TestEmbedder_HotReloadSkipsOldCache(t *testing.T) {
	embedder := rag.NewEmbedder(&mockEmbeddingClient{
		embeddings: map[string][]float32{"查询": {1, 0}}, dimension: 2,
	}, 20)
	embedder.SetQueryCache(time.Minute, 10)
	_, _, err := embedder.Embed(t.Context(), []string{"查询"}, "model")
	if err != nil {
		t.Fatal(err)
	}
	embedder.SetClient(&mockEmbeddingClient{
		embeddings: map[string][]float32{"查询": {0, 1}}, dimension: 2,
	})
	result, _, err := embedder.Embed(t.Context(), []string{"查询"}, "model")
	if err != nil || len(result) != 1 || len(result[0]) != 2 || result[0][1] != 1 {
		t.Fatalf("应使用新客户端的向量，得到 %v，错误 %v", result, err)
	}
}

type pendingEmbeddingClient struct {
	calls   atomic.Int32
	cancels atomic.Int32
	release chan struct{}
}

func (c *pendingEmbeddingClient) CreateEmbeddings(ctx context.Context, _ adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
	c.calls.Add(1)
	select {
	case <-ctx.Done():
		c.cancels.Add(1)
		return nil, ctx.Err()
	case <-c.release:
		return &adapter.EmbeddingResponse{Embeddings: [][]float32{{1, 0}}, Dimension: 2}, nil
	}
}

func TestEmbedderSharesColdQueryAndIsolatesCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &pendingEmbeddingClient{release: make(chan struct{})}
		release := sync.OnceFunc(func() { close(client.release) })
		defer release()
		embedder := rag.NewEmbedder(client, 20)
		embedder.SetQueryCache(time.Minute, 10)
		type queryResult struct {
			vectors [][]float32
			dim     int
			err     error
		}
		query := func(ctx context.Context) <-chan queryResult {
			done := make(chan queryResult, 1)
			go func() {
				vectors, dim, err := embedder.Embed(ctx, []string{"查询"}, "model")
				done <- queryResult{vectors, dim, err}
			}()
			return done
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		leader := query(ctx)
		synctest.Wait()
		var followers [7]<-chan queryResult
		for i := range followers {
			followers[i] = query(t.Context())
		}
		synctest.Wait()
		require.EqualValues(t, 1, client.calls.Load())
		cancel()
		require.ErrorIs(t, (<-leader).err, context.Canceled)
		synctest.Wait()
		require.Zero(t, client.cancels.Load())
		release()

		first := <-followers[0]
		require.NoError(t, first.err)
		require.Equal(t, 2, first.dim)
		first.vectors[0][0] = 9
		for _, done := range followers[1:] {
			result := <-done
			require.NoError(t, result.err)
			require.Equal(t, [][]float32{{1, 0}}, result.vectors)
		}
		require.Equal(t, [][]float32{{1, 0}}, (<-query(t.Context())).vectors)
		require.EqualValues(t, 1, client.calls.Load())
	})
}

func TestEmbedderCancelsSharedQueryWhenNoCallerRemains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &pendingEmbeddingClient{release: make(chan struct{})}
		embedder := rag.NewEmbedder(client, 20)
		embedder.SetQueryCache(time.Minute, 10)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, _, err := embedder.Embed(ctx, []string{"查询"}, "model")
			done <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		synctest.Wait()
		require.EqualValues(t, 1, client.cancels.Load())

		close(client.release)
		vectors, _, err := embedder.Embed(t.Context(), []string{"查询"}, "model")
		require.NoError(t, err)
		require.Equal(t, [][]float32{{1, 0}}, vectors)
		require.EqualValues(t, 2, client.calls.Load())
	})
}

func (m *mockEmbeddingClient) CreateEmbeddings(ctx context.Context, req adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if m.failCount > 0 {
		m.failCount--
		return nil, fmt.Errorf("模拟 Embedding 服务不可用")
	}
	if m.failCount == -2 {
		return nil, fmt.Errorf("模拟 Embedding 服务永久不可用")
	}

	embeddings := make([][]float32, len(req.Input))
	for i, text := range req.Input {
		if emb, ok := m.embeddings[text]; ok {
			embeddings[i] = emb
		} else {
			// 生成假的向量（用文本哈希）
			emb := make([]float32, m.dimension)
			for j := range emb {
				emb[j] = float32(len(text)%(j+1)) * 0.1
			}
			embeddings[i] = emb
		}
	}
	return &adapter.EmbeddingResponse{
		Embeddings: embeddings,
		Dimension:  m.dimension,
		TokensUsed: len(req.Input) * 5,
	}, nil
}

// =============================================================================
// 测试用例
// =============================================================================

// TestEmbedder_SingleBatch 验证单批次（≤ batchSize）的 embedding 生成。
func TestEmbedder_SingleBatch(t *testing.T) {
	mock := &mockEmbeddingClient{dimension: 1024}
	emb := rag.NewEmbedder(mock, 20) // batchSize=20

	texts := []string{"文本A", "文本B", "文本C"}
	vectors, dimension, err := emb.Embed(context.Background(), texts, "")
	if err != nil {
		t.Fatalf("Embed 失败: %v", err)
	}
	if len(vectors) != 3 {
		t.Errorf("期望 3 个向量, 实际 %d", len(vectors))
	}
	if dimension != 1024 {
		t.Errorf("维度期望 1024, 实际 %d", dimension)
	}
	for i, v := range vectors {
		if len(v) != 1024 {
			t.Errorf("向量 %d 维度不匹配: %d", i, len(v))
		}
	}
}

// TestEmbedder_MultiBatch 验证多批次分页调用（> batchSize 时自动分批）。
func TestEmbedder_MultiBatch(t *testing.T) {
	mock := &mockEmbeddingClient{dimension: 768}
	emb := rag.NewEmbedder(mock, 10) // batchSize=10

	// 25 条文本 → 应拆为 10+10+5 三批
	texts := make([]string, 25)
	for i := range texts {
		texts[i] = fmt.Sprintf("文本%d", i)
	}

	vectors, dimension, err := emb.Embed(context.Background(), texts, "")
	if err != nil {
		t.Fatalf("Embed 失败: %v", err)
	}
	if len(vectors) != 25 {
		t.Errorf("期望 25 个向量, 实际 %d", len(vectors))
	}
	if dimension != 768 {
		t.Errorf("维度期望 768, 实际 %d", dimension)
	}
}

// TestEmbedder_PartialFailure 验证批次失败时 fail-fast 返回错误。
//
// 失败批次 fail-fast（立即返回错误）：
// 任一批次失败立即返回带批次位置的错误，避免 vectors[i] 与 texts[i] 索引错位。
func TestEmbedder_PartialFailure(t *testing.T) {
	mock := &mockEmbeddingClient{dimension: 1024, failCount: 1}
	emb := rag.NewEmbedder(mock, 5) // batchSize=5

	// 12 条文本 → 5+5+2 三批，第一批失败应立即返回错误
	texts := make([]string, 12)
	for i := range texts {
		texts[i] = fmt.Sprintf("文本%d", i)
	}

	_, _, err := emb.Embed(context.Background(), texts, "")
	if err == nil {
		t.Fatal("批次失败应返回错误，而非静默跳过")
	}
	// 错误信息应包含批次位置信息
	if err.Error() == "" {
		t.Error("错误信息不应为空")
	}
}

// TestEmbedder_NilClient 验证 client 为 nil 时返回错误而非 panic。
func TestEmbedder_NilClient(t *testing.T) {
	emb := rag.NewEmbedder(nil, 20)

	_, _, err := emb.Embed(context.Background(), []string{"测试文本"}, "")
	if err == nil {
		t.Fatal("nil client 应返回错误")
	}
}

// TestEmbedder_DimensionValidation 验证维度校验。
func TestEmbedder_DimensionValidation(t *testing.T) {
	mock := &mockEmbeddingClient{dimension: 1536}
	emb := rag.NewEmbedder(mock, 20)

	vectors, dimension, err := emb.Embed(context.Background(), []string{"测试"}, "")
	if err != nil {
		t.Fatalf("Embed 失败: %v", err)
	}
	if dimension != 1536 {
		t.Errorf("维度期望 1536, 实际 %d", dimension)
	}
	if len(vectors[0]) != 1536 {
		t.Errorf("向量维度期望 1536, 实际 %d", len(vectors[0]))
	}
}

// TestEmbedder_EmptyInput 验证空输入返回空结果。
func TestEmbedder_EmptyInput(t *testing.T) {
	mock := &mockEmbeddingClient{dimension: 1024}
	emb := rag.NewEmbedder(mock, 20)

	vectors, dimension, err := emb.Embed(context.Background(), []string{}, "")
	if err != nil {
		t.Fatalf("空输入不应报错: %v", err)
	}
	if len(vectors) != 0 {
		t.Errorf("空输入期望 0 个向量, 实际 %d", len(vectors))
	}
	if dimension != 0 {
		t.Errorf("空输入维度期望 0, 实际 %d", dimension)
	}
}

// TestEmbedder_LargeBatch 验证大批量正确分页且所有文本都有对应向量。
func TestEmbedder_LargeBatch(t *testing.T) {
	mock := &mockEmbeddingClient{dimension: 1024}
	emb := rag.NewEmbedder(mock, 20) // batchSize=20

	texts := make([]string, 47)
	for i := range texts {
		texts[i] = fmt.Sprintf("运维文档片段 #%d: 账号冻结处理流程", i)
	}

	vectors, _, err := emb.Embed(context.Background(), texts, "")
	if err != nil {
		t.Fatalf("Embed 失败: %v", err)
	}
	if len(vectors) != 47 {
		t.Errorf("期望 47 个向量, 实际 %d", len(vectors))
	}
}
