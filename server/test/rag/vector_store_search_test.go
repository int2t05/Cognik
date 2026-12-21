//go:build integration

// Package rag_test 验证 HNSW 候选经过元数据过滤后的召回。
package rag_test

import (
	"testing"

	"cognik/internal/infra/adapter"
	"cognik/test/shared/dbutil"

	"github.com/stretchr/testify/require"
)

func TestPgvectorRetainsFilteredCandidates(t *testing.T) {
	db := dbutil.Open(t)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)

	// 将有效向量放在更近的跨库、跨模型和跨标签候选之后。
	statements := []string{
		`CREATE TEMP TABLE knowledge_bases (id bigint PRIMARY KEY, owner_id bigint, organization_id bigint, text_only boolean NOT NULL DEFAULT false)`,
		`INSERT INTO knowledge_bases(id) VALUES (1),(2)`,
		`CREATE TEMP TABLE knowledge_articles (
			id bigint PRIMARY KEY, kb_id bigint, status smallint, process_status text,
			serving_previous_index boolean DEFAULT false, article_type text, tags jsonb, chunk_count int DEFAULT 0, title text, content text
		)`,
		`CREATE TEMP TABLE knowledge_chunks (
			id bigint PRIMARY KEY, kb_id bigint, article_id bigint, content text,
			chunk_index int, embedding halfvec(3), embedding_model text
		)`,
		`INSERT INTO knowledge_articles VALUES
			(1, 1, 4, 'completed', false, 'guide', '["ops"]'),
			(2, 2, 4, 'completed', false, 'guide', '["ops"]'),
			(3, 1, 4, 'completed', false, 'guide', '["other"]'),
			(4, 1, 4, 'processing', true, 'guide', '["ops"]'),
			(5, 1, 4, 'processing', false, 'guide', '["ops"]'),
			(6, 1, 4, 'completed', false, 'reference', '["ops"]')`,
		`INSERT INTO knowledge_chunks
			SELECT i, CASE WHEN i <= 60 THEN 2 ELSE 1 END,
				CASE WHEN i <= 60 THEN 2 WHEN i <= 120 THEN 3 WHEN i <= 180 THEN 1
					WHEN i <= 200 THEN 5 ELSE 6 END,
				'distractor', i, '[1,0,0]', CASE WHEN i BETWEEN 121 AND 180 THEN 'different' ELSE 'fixture' END
			FROM generate_series(1, 220) AS i`,
		`INSERT INTO knowledge_chunks VALUES
			(221, 1, 1, 'first', 1, '[0.2,1,0]', 'fixture'),
			(222, 1, 4, 'previous index', 1, '[0.1,1,0]', 'fixture'),
			(223, 1, 1, 'empty embedding', 2, NULL, 'fixture'),
			(224, 1, 1, 'zero embedding', 3, '[0,0,0]', 'fixture')`,
		`CREATE INDEX fixture_hnsw ON knowledge_chunks USING hnsw (embedding halfvec_cosine_ops)`,
		`ANALYZE knowledge_articles`,
		`ANALYZE knowledge_chunks`,
		`SET enable_seqscan = off`,
		`SET hnsw.iterative_scan = off`,
	}
	for _, stmt := range statements {
		require.NoError(t, db.Exec(stmt).Error)
	}

	vectors, err := adapter.NewPgvectorStore(db)
	require.NoError(t, err)
	filter := adapter.VectorSearchFilter{EmbeddingModel: "fixture", ArticleType: "guide", Tags: []string{"ops"}}
	for _, efSearch := range []int{0, 4} {
		vectors.SetEfSearch(efSearch)
		results, err := vectors.CosineSearchFiltered(t.Context(), 1, []float32{1, 0, 0}, 3, filter)
		require.NoError(t, err, "ef_search=%d", efSearch)
		require.Len(t, results, 2, "ef_search=%d", efSearch)
		require.Equal(t, "first", results[0].Content)
		require.Equal(t, "previous index", results[1].Content)
		require.Greater(t, results[0].Score, results[1].Score)
	}
	for _, change := range []string{"owner_id=1", "owner_id=NULL, organization_id=3", "organization_id=NULL, text_only=true"} {
		require.NoError(t, db.Exec("UPDATE knowledge_bases SET "+change+" WHERE id=1").Error)
		results, err := vectors.CosineSearchFiltered(t.Context(), 1, []float32{1, 0, 0}, 3, filter)
		require.NoError(t, err)
		require.Empty(t, results)
	}
}
