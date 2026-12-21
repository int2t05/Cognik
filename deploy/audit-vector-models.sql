-- 盘点向量模型、维度和归属元数据。每行按文章和问题统计分块数。
BEGIN TRANSACTION READ ONLY;

WITH inventory AS (
    SELECT
        c.article_id,
        c.kb_id,
        a.id AS known_article_id,
        a.kb_id AS article_kb_id,
        a.status,
        a.process_status,
        kb.id AS known_kb_id,
        kb.embedding_model AS kb_model,
        c.embedding_model AS chunk_model,
        kb.vector_dimension AS kb_dimension,
        c.vector_dimension AS chunk_dimension,
        vector_dims(c.embedding) AS actual_dimension
    FROM knowledge_chunks c
    LEFT JOIN knowledge_articles a ON a.id = c.article_id
    LEFT JOIN knowledge_bases kb ON kb.id = c.kb_id
)
SELECT c.article_id, c.kb_id, c.status, c.process_status, issue.kind,
       COUNT(*) AS chunk_count
FROM inventory c
CROSS JOIN LATERAL (
    VALUES
        ('missing_article', c.known_article_id IS NULL),
        ('missing_knowledge_base', c.known_kb_id IS NULL),
        ('article_kb_mismatch', c.article_kb_id <> c.kb_id),
        ('missing_kb_model', c.known_kb_id IS NOT NULL AND NULLIF(btrim(c.kb_model), '') IS NULL),
        ('missing_chunk_model', NULLIF(btrim(c.chunk_model), '') IS NULL),
        ('model_mismatch', NULLIF(btrim(c.kb_model), '') IS NOT NULL
            AND NULLIF(btrim(c.chunk_model), '') IS NOT NULL AND c.chunk_model <> c.kb_model),
        ('missing_vector', c.actual_dimension IS NULL),
        ('chunk_dimension_mismatch', c.actual_dimension IS NOT NULL
            AND c.actual_dimension IS DISTINCT FROM c.chunk_dimension),
        ('kb_dimension_mismatch', c.known_kb_id IS NOT NULL AND c.actual_dimension IS NOT NULL
            AND c.actual_dimension IS DISTINCT FROM c.kb_dimension)
) AS issue(kind, present)
WHERE issue.present
GROUP BY c.article_id, c.kb_id, c.status, c.process_status, issue.kind
ORDER BY c.kb_id, c.article_id, issue.kind;

COMMIT;
