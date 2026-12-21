-- 盘点文章正文路径。按实际路径统计跨知识库引用，输出定位所需的文章 ID。
BEGIN TRANSACTION READ ONLY;

WITH paths AS (
    SELECT id, kb_id, status, NULLIF(minio_path, '') AS body_path
    FROM knowledge_articles
), references_by_path AS (
    SELECT body_path, COUNT(*) AS reference_count, MIN(id) AS reference_group
    FROM paths
    WHERE body_path IS NOT NULL
    GROUP BY body_path
), inventory AS (
    SELECT
        p.id AS article_id,
        p.kb_id,
        p.status,
        r.reference_group,
        COALESCE(r.reference_count, 0) AS reference_count,
        CASE
            WHEN p.body_path IS NULL THEN 'missing'
            WHEN p.body_path IN (
                format('cognik-documents/kb-%s/draft/article-%s.md', p.kb_id, p.id),
                format('cognik-documents/kb-%s/published/article-%s.md', p.kb_id, p.id)
            ) THEN 'canonical'
            WHEN p.body_path ~ '^cognik-documents/kb-[0-9]+/(draft|published)/article-[0-9]+[.]md$'
                THEN 'different_article_id_path'
            WHEN p.body_path ~ format('^cognik-documents/kb-%s/(draft|published)/[^/]+[.]md$', p.kb_id)
                THEN 'legacy_title_path'
            ELSE 'unexpected_path'
        END AS path_kind
    FROM paths p
    LEFT JOIN references_by_path r USING (body_path)
)
SELECT article_id, kb_id, status, path_kind, reference_group, reference_count
FROM inventory
WHERE path_kind <> 'canonical' OR reference_count > 1
ORDER BY reference_group NULLS LAST, article_id;

COMMIT;
