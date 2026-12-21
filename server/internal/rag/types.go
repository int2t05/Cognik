// Package rag 实现自建 RAG 检索引擎：分块、BM25、向量、RRF 融合、重排序、文档异步处理。
// rag 包不依赖 HTTP 层，仅依赖 adapter 接口（EmbeddingClient/VectorStore）。
package rag

import (
	"context"
)

// =============================================================================
// Retriever 接口
// =============================================================================

// Retriever 定义检索引擎接口，向量检索器与 BM25 检索器均实现此接口。
type Retriever interface {
	// Retrieve 执行检索，返回 topK 个最相关的结果。
	Retrieve(ctx context.Context, query string, kbID int64, topK int) ([]RetrievalResult, error)
}

// =============================================================================
// 内部模块接口
// =============================================================================

// TextChunker 文本分块接口。
type TextChunker interface {
	Split(text string) []string
}

// TextEmbedder 文本向量化接口。
type TextEmbedder interface {
	Embed(ctx context.Context, texts []string, model string) ([][]float32, int, error)
}

// =============================================================================
// 检索结果类型
// =============================================================================

// RetrievalResult 单条检索命中结果。
type RetrievalResult struct {
	FullBody    bool     `json:"-"`           // 分块与已发布标题和正文完全一致，且未被裁剪
	ChunkID     int64    `json:"chunk_id"`    // knowledge_chunks.id
	ArticleID   int64    `json:"article_id"`  // knowledge_articles.id
	Content     string   `json:"content"`     // 分块文本内容
	Score       float64  `json:"score"`       // 召回排序分，量纲取决于检索路径
	RerankScore *float64 `json:"-"`           // 重排模型相关性分数 [0,1]，未评分时为空
	Source      string   `json:"source"`      // 检索来源："vector" | "bm25" | "hybrid"
	ChunkIndex  int      `json:"chunk_index"` // 分块序号
}
