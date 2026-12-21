//go:build integration

// Package rag_test 验证长文档向量批量写入及事务回滚。
package rag_test

import (
	"testing"

	"cognik/internal/infra/adapter"
	"cognik/test/shared/dbutil"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestPgvectorLargeChunkWritesAreAtomic(t *testing.T) {
	db := dbutil.Open(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	// 使用会话内临时表缩小测试向量维度，仍走真实 halfvec 写入协议。
	require.NoError(t, db.Exec(`CREATE TEMP TABLE knowledge_chunks (
		id bigserial PRIMARY KEY, article_id bigint NOT NULL, kb_id bigint NOT NULL,
		content text NOT NULL CONSTRAINT fixture_accept_content CHECK (content <> 'rejected'),
		chunk_index integer NOT NULL, embedding halfvec(3) NOT NULL,
		embedding_model text NOT NULL, vector_dimension integer NOT NULL,
		chunk_hash text NOT NULL, created_at timestamptz NOT NULL
	)`).Error)
	vectors, err := adapter.NewPgvectorStore(db)
	require.NoError(t, err)
	ctx := t.Context()
	const articleID int64 = 1
	old := adapter.VectorChunk{ArticleID: articleID, KBID: 1, Content: "old", Embedding: []float32{1, 0, 0},
		VectorDimension: 3, EmbeddingModel: "fixture", ChunkHash: "old"}
	require.NoError(t, vectors.BatchInsert(ctx, []adapter.VectorChunk{old}))
	oldChunks, err := vectors.GetChunksByArticle(ctx, articleID)
	require.NoError(t, err)
	require.Len(t, oldChunks, 1)

	// 8192 行共有 65536 个绑定参数，超过单条查询的协议上限。
	chunks := make([]adapter.VectorChunk, 8192)
	for i := range chunks {
		chunks[i] = old
		chunks[i].ChunkIndex = i
		chunks[i].Content = "new"
	}
	last := &chunks[len(chunks)-1]
	last.Content = "rejected"
	replace := func() error {
		return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return vectors.ReplaceVectorsWithTx(ctx, tx, articleID, chunks)
		})
	}
	require.ErrorContains(t, replace(), "fixture_accept_content")
	stored, err := vectors.GetChunksByArticle(ctx, articleID)
	require.NoError(t, err)
	require.Equal(t, oldChunks, stored)
	require.ErrorContains(t, vectors.BatchInsert(ctx, chunks), "fixture_accept_content")
	stored, err = vectors.GetChunksByArticle(ctx, articleID)
	require.NoError(t, err)
	require.Equal(t, oldChunks, stored)

	last.Content = "last"
	require.NoError(t, replace())
	stored, err = vectors.GetChunksByArticle(ctx, articleID)
	require.NoError(t, err)
	require.Len(t, stored, len(chunks))
	require.Equal(t, "new", stored[0].Content)
	require.Equal(t, "last", stored[len(stored)-1].Content)
	require.Equal(t, len(chunks)-1, stored[len(stored)-1].ChunkIndex)
	require.Error(t, vectors.ReplaceVectors(ctx, articleID, nil))
	require.NoError(t, vectors.ReplaceVectors(ctx, articleID, chunks))
	stored, err = vectors.GetChunksByArticle(ctx, articleID)
	require.NoError(t, err)
	require.Len(t, stored, len(chunks))
}
