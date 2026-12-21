//go:build integration

package tools

import (
	"testing"
	"time"

	"cognik/internal/domain/knowledge"
	"cognik/internal/infra/adapter"
	"cognik/internal/rag"
	"cognik/internal/shared/model"
	"cognik/test/shared/dbutil"
	"github.com/stretchr/testify/require"
)

func TestTextOnlyIndex(t *testing.T) {
	ctx := t.Context()
	db := dbutil.Open(t).Begin()
	require.NoError(t, db.Error)
	defer db.Rollback()
	kb := model.KnowledgeBase{Name: "文本库", RAGWorkspaceSlug: "text-index", EmbeddingModel: "old-model"}
	require.NoError(t, db.Create(&kb).Error)
	article := model.KnowledgeArticle{KBID: kb.ID, Title: "操作手册", Status: model.ArticleStatusPublished, ProcessStatus: "completed"}
	require.NoError(t, db.Create(&article).Error)
	store, err := adapter.NewPgvectorStore(db)
	require.NoError(t, err)
	client := func(name string) *adapter.OpenAIEmbeddingClient {
		return adapter.NewOpenAIEmbeddingClient("", "", name, 1024, time.Second)
	}
	embed := rag.NewEmbedder(client("old-model"), 20)
	vr := rag.NewVectorRetriever(embed, store)
	require.True(t, vr.Enabled())
	embed.SetClient(client(""))
	require.False(t, vr.Enabled())
	hits, err := vr.Retrieve(ctx, "备份", kb.ID, 3)
	require.NoError(t, err)
	require.Empty(t, hits)
	proc := rag.NewProcessor(nil, rag.NewChunker(512, 50), embed, store, nil, 1)
	defer proc.Stop()
	bm := rag.NewBM25Retriever(rag.NewGseSegmenter(), time.Minute).WithSource(knowledge.NewKnowledgeRepo(db))
	search := NewKBStoreImpl(vr, bm, nil, nil, 5, nil)
	for i, word := range []string{"备份", "恢复"} {
		key := []string{"COGNIK_BACKUP", "RESTORE_FLAG"}[i]
		content := word + "操作说明：" + key
		_, chunks, err := proc.PrepareRevision(ctx, article.ID, kb.ID, content, kb.EmbeddingModel, nil)
		require.NoError(t, err)
		require.Len(t, chunks, 1)
		require.Empty(t, chunks[0].EmbeddingModel)
		require.Zero(t, chunks[0].VectorDimension)
		require.NoError(t, store.ReplaceVectorsWithTx(ctx, db, article.ID, chunks))
		require.NoError(t, db.Model(&article).Update("content", content).Error)
		var count int64
		require.NoError(t, db.Table("knowledge_chunks").Where("article_id=? AND embedding IS NULL", article.ID).Count(&count).Error)
		require.EqualValues(t, 1, count)
		result, err := search.Search(ctx, key, kb.ID, 3, KBFilter{})
		require.NoError(t, err)
		require.Len(t, result.Entries, 1)
	}
	old, err := search.Search(ctx, "COGNIK_BACKUP", kb.ID, 3, KBFilter{})
	require.NoError(t, err)
	require.Empty(t, old.Entries)

	// 全局重新启用后，已有库仍可独立禁止排队任务及修订向量化。
	embed.SetClient(client("old-model"))
	svc := knowledge.NewKnowledgeService(knowledge.NewKnowledgeRepo(db), knowledge.WithEmbedder(embed))
	require.NoError(t, db.Model(&kb).Update("text_only", true).Error)
	_, chunks, err := proc.PrepareRevision(ctx, article.ID, kb.ID, "修订后正文", kb.EmbeddingModel, svc.AllowsEmbedding)
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	require.Empty(t, chunks[0].Embedding)
	require.Empty(t, chunks[0].EmbeddingModel)
	require.NoError(t, db.Model(&kb).Update("text_only", false).Error)
	allowed, err := svc.AllowsEmbedding(ctx, kb.ID)
	require.NoError(t, err)
	require.True(t, allowed)
}
