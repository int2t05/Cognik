// Package adapter 提供外部服务的适配层。
package adapter

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"

	"cognik/internal/shared/model"

	"gorm.io/gorm"
)

// =============================================================================
// 接口定义
// =============================================================================

// VectorStore 定义 pgvector 向量存储接口。
type VectorStore interface {
	// BatchInsert 批量写入分块向量（使用 halfvec 半精度）。
	BatchInsert(ctx context.Context, chunks []VectorChunk) error

	// CosineSearch 余弦相似度检索（使用 pgvector <=> 算子）。
	CosineSearch(ctx context.Context, kbID int64, embedding []float32, topK int) ([]SearchResult, error)

	// CosineSearchFiltered 支持向量模型和文章属性过滤的余弦检索。
	CosineSearchFiltered(ctx context.Context, kbID int64, embedding []float32, topK int, filter VectorSearchFilter) ([]SearchResult, error)

	// DeleteByArticle 删除指定文章的所有向量分块。
	DeleteByArticle(ctx context.Context, articleID int64) error

	// DeleteByKB 删除指定知识库的所有向量分块。
	DeleteByKB(ctx context.Context, kbID int64) error

	// CountByKB 统计知识库的分块总数。
	CountByKB(ctx context.Context, kbID int64) (int64, error)

	// ReplaceVectors 原子替换文章向量（事务内先删旧后写新）。
	ReplaceVectors(ctx context.Context, articleID int64, chunks []VectorChunk) error

	// ReplaceVectorsWithTx 在调用方提供的 GORM 事务内替换向量（不自管 Begin/Commit）。
	// 用于发布终态原子提交：向量写入与 process_status='completed' 同一事务，避免孤儿向量。
	ReplaceVectorsWithTx(ctx context.Context, tx *gorm.DB, articleID int64, chunks []VectorChunk) error

	// GetChunksByArticle 获取指定文章的所有分块内容（不含向量）。
	GetChunksByArticle(ctx context.Context, articleID int64) ([]ChunkContent, error)

	// GetChunkSnapshots 获取增量发布所需的正文哈希、模型及向量。
	GetChunkSnapshots(ctx context.Context, articleID int64) ([]ChunkSnapshot, error)
}

// VectorSearchFilter 约束参与向量比较的模型和文章属性。
type VectorSearchFilter struct {
	EmbeddingModel string
	ArticleType    string
	Tags           []string
}

// =============================================================================
// 类型定义
// =============================================================================

// VectorChunk 待写入的向量分块。
type VectorChunk struct {
	ArticleID       int64     `json:"article_id"`
	KBID            int64     `json:"kb_id"`
	Content         string    `json:"content"`
	ChunkIndex      int       `json:"chunk_index"`
	Embedding       []float32 `json:"embedding"`
	EmbeddingModel  string    `json:"embedding_model"`
	VectorDimension int       `json:"vector_dimension"`
	ChunkHash       string    `json:"chunk_hash"` // SHA256 增量比对
}

// SearchResult 向量检索结果。
type SearchResult struct {
	FullBody   bool    `json:"-"` // 分块与已发布标题和正文完全一致，且未被裁剪
	ChunkID    int64   `json:"chunk_id"`
	ArticleID  int64   `json:"article_id"`
	Content    string  `json:"content"`
	ChunkIndex int     `json:"chunk_index"`
	Score      float64 `json:"score"`
}

// ChunkContent 分块内容（不含向量，用于重索引）。
type ChunkContent struct {
	ID         int64  `json:"id"`
	Content    string `json:"content"`
	ChunkIndex int    `json:"chunk_index"`
}

// ChunkSnapshot 分块快照，按正文哈希及模型判断向量能否复用。
// EmbeddingText 由 ParsePgVectorText 还原为 []float32。
type ChunkSnapshot struct {
	ChunkHash      string `json:"chunk_hash"`
	EmbeddingText  string `json:"embedding_text"`
	EmbeddingModel string `json:"embedding_model"`
}

// =============================================================================
// pgvector 实现
// =============================================================================

// PgvectorStore 实现 VectorStore，复用 GORM 连接池。
type PgvectorStore struct {
	db         *sql.DB
	maxRetries int
	efSearch   int // HNSW 查询时 ef_search（>0 时在只读事务内 SET LOCAL，连接池安全）
}

// NewPgvectorStore 创建 PgvectorStore 实例，复用 GORM DB 连接池。
func NewPgvectorStore(gormDB *gorm.DB) (*PgvectorStore, error) {
	db, err := gormDB.DB()
	if err != nil {
		return nil, fmt.Errorf("获取 GORM 底层 sql.DB 失败: %w", err)
	}
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("pgvector Ping 失败: %w", err)
	}
	return &PgvectorStore{db: db, maxRetries: defaultMaxRetries}, nil
}

// SetEfSearch 设置 HNSW 查询时 ef_search（ef_search 必须 ≥ LIMIT；越大召回越高、延迟越大）。
// 仅查询时生效，不重建索引。0 表示用 pgvector 默认值 40。
func (s *PgvectorStore) SetEfSearch(n int) { s.efSearch = n }

// Close 关闭与 GORM 共享的底层连接（由 GORM 管理生命周期，此方法为 no-op）。
func (s *PgvectorStore) Close() error { return nil }

// =============================================================================
// BatchInsert — 批量写入向量
// =============================================================================

// vectorWriteBatchSize 将单条 INSERT 限制在 4096 个绑定参数，并限制单批向量编码开销。
const vectorWriteBatchSize = 512

// BatchInsert 批量写入分块向量。
func (s *PgvectorStore) BatchInsert(ctx context.Context, chunks []VectorChunk) error {
	if len(chunks) == 0 {
		return nil
	}

	// 维度校验在应用层做，避免到 pgvector 才失败、难以定位
	var expectedDim int
	for i, c := range chunks {
		if len(c.Embedding) == 0 {
			continue
		}
		if expectedDim == 0 {
			expectedDim = len(c.Embedding)
		} else if len(c.Embedding) != expectedDim {
			return fmt.Errorf("chunk %d embedding 维度不一致: 预期 %d, 实际 %d (article_id=%d, chunk_index=%d)",
				i, expectedDim, len(c.Embedding), c.ArticleID, c.ChunkIndex)
		}
		if c.VectorDimension != 0 && c.VectorDimension != len(c.Embedding) {
			return fmt.Errorf("chunk %d VectorDimension 与实际 embedding 长度不匹配: VectorDimension=%d, len(embedding)=%d (article_id=%d)",
				i, c.VectorDimension, len(c.Embedding), c.ArticleID)
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启批量向量写入事务失败: %w", err)
	}
	defer tx.Rollback()
	if err := insertVectorBatches(chunks, func(query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// =============================================================================
// CosineSearch — 余弦相似度检索
// =============================================================================

// CosineSearch 使用 <=> 算子检索 topK 相似向量；1 - 距离 = 相似度分数。
func (s *PgvectorStore) CosineSearch(ctx context.Context, kbID int64, embedding []float32, topK int) ([]SearchResult, error) {
	return s.CosineSearchFiltered(ctx, kbID, embedding, topK, VectorSearchFilter{})
}

// CosineSearchFiltered 查询发布完成且符合指定模型与元数据筛选条件的分块。
func (s *PgvectorStore) CosineSearchFiltered(ctx context.Context, kbID int64, embedding []float32, topK int, filter VectorSearchFilter) ([]SearchResult, error) {
	if len(embedding) == 0 {
		return nil, fmt.Errorf("embedding 为空，无法执行向量检索 (kb_id=%d)", kbID)
	}
	if topK <= 0 {
		topK = 10
	} else if topK > 100 {
		topK = 100
	}

	query := `SELECT kc.id, kc.article_id, kc.content, kc.chunk_index, ` + model.FullArticleBodySQL + `,
		1 - (kc.embedding <=> $1::halfvec) AS score
		FROM knowledge_chunks kc
		JOIN knowledge_articles ka ON ka.id = kc.article_id AND ka.kb_id = kc.kb_id
		JOIN knowledge_bases kb ON kb.id=kc.kb_id AND kb.owner_id IS NULL AND kb.organization_id IS NULL AND NOT kb.text_only
 WHERE kc.kb_id = $2 AND kc.embedding IS NOT NULL AND ka.status = 4
			AND (ka.process_status = 'completed' OR ka.serving_previous_index)`
	args := []interface{}{float32ToPgVector(embedding), kbID}
	if filter.EmbeddingModel != "" {
		query += fmt.Sprintf(" AND kc.embedding_model = $%d", len(args)+1)
		args = append(args, filter.EmbeddingModel)
	}

	// 类型精确匹配，标签匹配任一项。
	if filter.ArticleType != "" {
		query += fmt.Sprintf(` AND ka.article_type = $%d`, len(args)+1)
		args = append(args, filter.ArticleType)
	}
	if len(filter.Tags) > 0 {
		query += fmt.Sprintf(` AND ka.tags ?| $%d::text[]`, len(args)+1)
		args = append(args, filter.Tags)
	}

	limit := fmt.Sprintf(" LIMIT %d", topK)
	search := func(runQuery func(context.Context, string, ...any) (*sql.Rows, error)) ([]SearchResult, error) {
		run := func(order string) ([]SearchResult, error) {
			rows, err := runQuery(ctx, query+order+limit, args...)
			if err != nil {
				return nil, err
			}
			return scanSearchRows(rows, kbID)
		}
		results, err := run(` ORDER BY kc.embedding <=> $1::halfvec`)
		if err != nil {
			return nil, err
		}
		if len(results) >= topK {
			return results, nil
		}

		// HNSW 先取近邻再应用筛选，候选不足时对符合条件的向量做精确排序。
		// 加零保持距离顺序，同时让规划器不使用 HNSW 的近似排序。
		return run(` AND kc.embedding <=> $1::halfvec < 'Infinity'::float8
			ORDER BY (kc.embedding <=> $1::halfvec) + 0`)
	}

	if s.efSearch <= 0 {
		return search(s.db.QueryContext)
	}

	// SET LOCAL 仅在当前事务内生效，避免影响连接池中的后续查询。
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("开启 ef_search 事务失败 (kb_id=%d): %w", kbID, err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL hnsw.ef_search = %d", s.efSearch)); err != nil {
		return nil, fmt.Errorf("设置 ef_search 失败: %w", err)
	}
	results, err := search(tx.QueryContext)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交 ef_search 事务失败 (kb_id=%d): %w", kbID, err)
	}
	return results, nil
}

// scanSearchRows 读取并关闭向量检索结果。
func scanSearchRows(rows *sql.Rows, kbID int64) ([]SearchResult, error) {
	defer rows.Close()
	var results []SearchResult
	for rows.Next() {
		var r SearchResult
		if err := rows.Scan(&r.ChunkID, &r.ArticleID, &r.Content, &r.ChunkIndex, &r.FullBody, &r.Score); err != nil {
			return nil, fmt.Errorf("扫描检索结果失败 (kb_id=%d): %w", kbID, err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// =============================================================================
// Delete / Count / Get
// =============================================================================

// DeleteByArticle 按文章 ID 删除所有向量分块。
func (s *PgvectorStore) DeleteByArticle(ctx context.Context, articleID int64) error {
	_, err := s.db.ExecContext(ctx,
		"DELETE FROM knowledge_chunks WHERE article_id = $1", articleID)
	if err != nil {
		return fmt.Errorf("删除文章向量失败 (article_id=%d): %w", articleID, err)
	}
	return nil
}

// DeleteByKB 按知识库 ID 删除所有向量分块。
func (s *PgvectorStore) DeleteByKB(ctx context.Context, kbID int64) error {
	_, err := s.db.ExecContext(ctx,
		"DELETE FROM knowledge_chunks WHERE kb_id = $1", kbID)
	if err != nil {
		return fmt.Errorf("删除知识库向量失败 (kb_id=%d): %w", kbID, err)
	}
	return nil
}

// ReplaceVectors 原子替换文章向量（事务内先删旧后写新，回滚时旧向量完整恢复）。
func (s *PgvectorStore) ReplaceVectors(ctx context.Context, articleID int64, chunks []VectorChunk) error {
	if len(chunks) == 0 {
		return fmt.Errorf("替换索引时至少需要一个分块")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ReplaceVectors 开启事务失败: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		"DELETE FROM knowledge_chunks WHERE article_id = $1", articleID); err != nil {
		return fmt.Errorf("ReplaceVectors 删除旧向量失败: %w", err)
	}

	if err := insertVectorBatches(chunks, func(query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		return err
	}

	return tx.Commit()
}

// ReplaceVectorsWithTx 在调用方提供的 GORM 事务内替换向量（不自管 Begin/Commit）。
// 用于发布终态原子提交：向量写入与 process_status='completed' 同一事务，避免孤儿向量。
func (s *PgvectorStore) ReplaceVectorsWithTx(ctx context.Context, tx *gorm.DB, articleID int64, chunks []VectorChunk) error {
	if len(chunks) == 0 {
		return fmt.Errorf("替换索引时至少需要一个分块")
	}
	tx = tx.WithContext(ctx)
	if err := tx.Exec("DELETE FROM knowledge_chunks WHERE article_id = ?", articleID).Error; err != nil {
		return fmt.Errorf("ReplaceVectorsWithTx 删除旧向量失败: %w", err)
	}
	return insertVectorBatches(chunks, func(query string, args ...any) error {
		return tx.Exec(query, args...).Error
	})
}

// insertVectorBatches 在调用方事务内分批写入，同一批失败会中止后续批次。
func insertVectorBatches(chunks []VectorChunk, exec func(string, ...any) error) error {
	for i, ch := range chunks {
		if len(ch.Embedding) == 0 && (ch.EmbeddingModel != "" || ch.VectorDimension != 0) {
			return fmt.Errorf("分块 %d 声明了向量模型或维度但缺少向量", i)
		}
	}
	start := 0
	for batch := range slices.Chunk(chunks, vectorWriteBatchSize) {
		query, args := buildInsertChunksSQL(batch)
		if err := exec(query, args...); err != nil {
			return fmt.Errorf("写入向量批次失败（分块 %d–%d，共 %d）: %w", start+1, start+len(batch), len(chunks), err)
		}
		start += len(batch)
	}
	return nil
}

// buildInsertChunksSQL 构造批量 INSERT 语句与参数（halfvec 半精度向量）。
func buildInsertChunksSQL(chunks []VectorChunk) (string, []any) {
	query := "INSERT INTO knowledge_chunks (article_id, kb_id, content, chunk_index, embedding, embedding_model, vector_dimension, chunk_hash, created_at) VALUES "
	placeholders := make([]string, 0, len(chunks))
	args := make([]any, 0, len(chunks)*8)
	for i, ch := range chunks {
		base := i * 8
		placeholders = append(placeholders,
			fmt.Sprintf("($%d, $%d, $%d, $%d, $%d::halfvec, $%d, $%d, $%d, NOW())",
				base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8))
		var embedding any
		if len(ch.Embedding) > 0 {
			embedding = float32ToPgVector(ch.Embedding)
		}
		args = append(args, ch.ArticleID, ch.KBID, ch.Content, ch.ChunkIndex,
			embedding, ch.EmbeddingModel, ch.VectorDimension, ch.ChunkHash)
	}
	query += strings.Join(placeholders, ", ")
	return query, args
}

// CountByKB 统计知识库的分块总数。
func (s *PgvectorStore) CountByKB(ctx context.Context, kbID int64) (int64, error) {
	var count int64
	err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM knowledge_chunks WHERE kb_id = $1", kbID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("统计分块数失败 (kb_id=%d): %w", kbID, err)
	}
	return count, nil
}

// GetChunksByArticle 获取指定文章的所有分块内容（不含向量，用于重索引）。
func (s *PgvectorStore) GetChunksByArticle(ctx context.Context, articleID int64) ([]ChunkContent, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, content, chunk_index FROM knowledge_chunks WHERE article_id = $1 ORDER BY chunk_index",
		articleID)
	if err != nil {
		return nil, fmt.Errorf("查询分块失败 (article_id=%d): %w", articleID, err)
	}
	defer rows.Close()

	var chunks []ChunkContent
	for rows.Next() {
		var c ChunkContent
		if err := rows.Scan(&c.ID, &c.Content, &c.ChunkIndex); err != nil {
			return nil, fmt.Errorf("扫描分块失败: %w", err)
		}
		chunks = append(chunks, c)
	}
	return chunks, rows.Err()
}

// GetChunkSnapshots 获取分块快照，用于判断已存向量能否复用。
func (s *PgvectorStore) GetChunkSnapshots(ctx context.Context, articleID int64) ([]ChunkSnapshot, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT chunk_hash, COALESCE(embedding::text, ''), embedding_model FROM knowledge_chunks WHERE article_id = $1 ORDER BY chunk_index",
		articleID)
	if err != nil {
		return nil, fmt.Errorf("查询分块快照失败 (article_id=%d): %w", articleID, err)
	}
	defer rows.Close()

	var snapshots []ChunkSnapshot
	for rows.Next() {
		var ss ChunkSnapshot
		if err := rows.Scan(&ss.ChunkHash, &ss.EmbeddingText, &ss.EmbeddingModel); err != nil {
			return nil, fmt.Errorf("扫描分块快照失败: %w", err)
		}
		snapshots = append(snapshots, ss)
	}
	return snapshots, rows.Err()
}

// =============================================================================
// 辅助函数
// =============================================================================

// ParsePgVectorText 将 pgvector ::text 输出还原为 []float32，用于增量发布复用旧 embedding。
func ParsePgVectorText(text string) ([]float32, error) {
	text = strings.TrimSpace(text)
	if len(text) < 2 || text[0] != '[' || text[len(text)-1] != ']' {
		return nil, fmt.Errorf("非法的 pgvector text 格式: %s", text)
	}
	inner := text[1 : len(text)-1]
	if inner == "" {
		return []float32{}, nil
	}
	parts := strings.Split(inner, ",")
	result := make([]float32, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		var f float64
		if _, err := fmt.Sscanf(p, "%f", &f); err != nil {
			return nil, fmt.Errorf("解析 pgvector 数值失败: %q: %w", p, err)
		}
		result = append(result, float32(f))
	}
	return result, nil
}

// float32ToPgVector 将 []float32 转为 pgvector 数组字面量（配合 ::halfvec）。
// NaN/Inf 用 0.0 替代（pgvector 不接受非有限值），记 Warn 以排查上游。
func float32ToPgVector(v []float32) string {
	if len(v) == 0 {
		return "[]"
	}
	// halfvec(FP16) 精度约 3.3 位十进制有效数字，%.8f 已充分保留原始值
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			f = 0.0
			slog.Warn("向量含 NaN/Inf，已替换为 0.0", "index", i)
		}
		b.WriteString(fmt.Sprintf("%.8f", f))
	}
	b.WriteByte(']')
	return b.String()
}
