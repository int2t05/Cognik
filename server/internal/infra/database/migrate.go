// Package database 负责初始化 PostgreSQL 数据库连接、GORM 自动迁移和种子数据。
package database

import (
	"fmt"
	"os"

	"cognik/internal/shared/model"

	"gorm.io/gorm"
)

// AutoMigrate 自动迁移所有数据模型和索引。
// dim 为向量维度（halfvec(N)），由 config 注入；更换 embedding 模型须保持同维度并清库重建。
func AutoMigrate(db *gorm.DB, dim int) error {
	if dim <= 0 {
		dim = 1536 // 默认 1536（DashScope text-embedding-v2）
	}
	if err := db.Exec("CREATE EXTENSION IF NOT EXISTS vector").Error; err != nil {
		return fmt.Errorf("启用 pgvector 失败: %w", err)
	}

	if err := db.AutoMigrate(
		&model.User{}, &model.AuthSession{}, &model.AuthLoginFailure{}, &model.Role{}, &model.UserRole{}, &model.Menu{}, &model.RoleMenu{},
		&model.TurboSetting{}, &model.TurboGap{},
		&model.Ticket{}, &model.TicketRecord{},
		&model.KnowledgeBase{}, &model.PrivateAsset{}, &model.VaultLink{}, &model.KnowledgeArticle{}, &model.KnowledgeChunk{}, &model.AgentDraftReceipt{}, &model.ArticleRevision{}, &model.RevisionFileCleanup{},
		&model.ChatSession{}, &model.ChatMessage{},
		&model.AuditLog{}, &model.Message{},
	); err != nil {
		return err
	}

	for _, sql := range []string{
		"CREATE INDEX IF NOT EXISTS idx_turbo_source_due ON tickets (turbo_ready_at, id) WHERE turbo_review = 'indexed' AND turbo_ready_at IS NOT NULL",
		"CREATE INDEX IF NOT EXISTS idx_turbo_revision_due ON tickets (turbo_revision_at, id) WHERE turbo_revision_at IS NOT NULL",
		"CREATE INDEX IF NOT EXISTS idx_tickets_created_at ON tickets(created_at DESC)",
		"CREATE INDEX IF NOT EXISTS idx_chat_created_at ON chat_sessions(created_at DESC)",
		"CREATE INDEX IF NOT EXISTS idx_audit_created_at ON audit_logs(created_at DESC)",
		"CREATE INDEX IF NOT EXISTS idx_messages_unread_user ON messages(user_id) WHERE NOT is_read",
	} {
		if err := db.Exec(sql).Error; err != nil {
			return err
		}
	}

	// halfvec(dim) 列：维度可配，支持 HNSW 索引
	if err := db.Exec(fmt.Sprintf(`
		DO $$ BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'knowledge_chunks' AND column_name = 'embedding'
			) THEN
				ALTER TABLE knowledge_chunks ADD COLUMN embedding halfvec(%d);
			END IF;
		END $$;
	`, dim)).Error; err != nil {
		return fmt.Errorf("添加 knowledge_chunks.embedding 列失败: %w", err)
	}

	var embeddingType string
	if err := db.Raw(`SELECT format_type(atttypid, atttypmod)
		FROM pg_attribute WHERE attrelid = 'knowledge_chunks'::regclass AND attname = 'embedding' AND NOT attisdropped`).
		Scan(&embeddingType).Error; err != nil {
		return fmt.Errorf("读取向量列维度失败: %w", err)
	}
	if expected := fmt.Sprintf("halfvec(%d)", dim); embeddingType != expected {
		return fmt.Errorf("现有向量列为 %s，配置要求 %s；请核对嵌入模型和索引迁移", embeddingType, expected)
	}

	if err := db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_chunks_embedding ON knowledge_chunks
			USING hnsw (embedding halfvec_cosine_ops)
			WITH (m = 16, ef_construction = 200)
	`).Error; err != nil {
		return fmt.Errorf("创建 HNSW 索引失败: %w", err)
	}

	// metadata 过滤索引：tags JSONB GIN（?| 任一匹配）+ article_type B-tree（精确匹配）
	if err := db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_articles_tags_gin ON knowledge_articles USING GIN (tags)
	`).Error; err != nil {
		return fmt.Errorf("创建 knowledge_articles.tags GIN 索引失败: %w", err)
	}
	if err := db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_articles_article_type ON knowledge_articles (article_type)
	`).Error; err != nil {
		return fmt.Errorf("创建 knowledge_articles.article_type 索引失败: %w", err)
	}

	return installBM25RevisionTracking(db)
}

// installBM25RevisionTracking 在文章数据的事务内维护检索版本与每篇文章最后一次变更。
func installBM25RevisionTracking(db *gorm.DB) error {
	err := db.Transaction(func(tx *gorm.DB) error {
		// 滚动启动只在需要安装时锁定业务表，多个实例共享安装锁。
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext('cognik.knowledge_bm25_revision'))`).Error; err != nil {
			return err
		}
		var installed bool
		if err := tx.Raw(`SELECT EXISTS (
			SELECT 1 FROM pg_trigger WHERE tgrelid = 'knowledge_articles'::regclass
				AND tgname = 'knowledge_articles_bm25_revision'
				AND NOT tgisinternal AND pg_get_triggerdef(oid) LIKE '%serving_previous_index%content%'
		)`).Scan(&installed).Error; err != nil || installed {
			return err
		}
		for _, statement := range []string{
			`LOCK TABLE knowledge_articles IN SHARE ROW EXCLUSIVE MODE`,
			`ALTER TABLE knowledge_bases ADD COLUMN IF NOT EXISTS bm25_revision bigint NOT NULL DEFAULT 0`,
			`CREATE TABLE IF NOT EXISTS knowledge_bm25_changes (
				kb_id bigint NOT NULL REFERENCES knowledge_bases(id) ON DELETE CASCADE,
				article_id bigint NOT NULL,
				revision bigint NOT NULL,
				PRIMARY KEY(kb_id, article_id)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_bm25_changes_revision ON knowledge_bm25_changes (kb_id, revision)`,
			fmt.Sprintf(`CREATE OR REPLACE FUNCTION record_knowledge_bm25_change() RETURNS trigger AS $$
			DECLARE
				target knowledge_articles%%ROWTYPE;
				was_visible boolean := false;
				is_visible boolean := false;
				next_revision bigint;
			BEGIN
				IF TG_OP <> 'INSERT' THEN
					target := OLD;
					was_visible := OLD.status = %[1]d AND (OLD.process_status = 'completed' OR OLD.serving_previous_index);
				END IF;
				IF TG_OP <> 'DELETE' THEN
					target := NEW;
					is_visible := NEW.status = %[1]d AND (NEW.process_status = 'completed' OR NEW.serving_previous_index);
				END IF;
				IF NOT (was_visible OR is_visible) THEN
					RETURN NULL;
				END IF;
				IF was_visible AND is_visible AND
				   NOT (OLD.serving_previous_index AND NOT NEW.serving_previous_index) AND
				   ROW(OLD.title, OLD.tags, OLD.article_type, OLD.source_type, OLD.content) IS NOT DISTINCT FROM
				   ROW(NEW.title, NEW.tags, NEW.article_type, NEW.source_type, NEW.content) THEN
					RETURN NULL;
				END IF;

				UPDATE knowledge_bases SET bm25_revision = bm25_revision + 1
					WHERE id = target.kb_id RETURNING bm25_revision INTO next_revision;
				IF FOUND THEN
					INSERT INTO knowledge_bm25_changes (kb_id, article_id, revision)
						VALUES (target.kb_id, target.id, next_revision)
						ON CONFLICT (kb_id, article_id) DO UPDATE SET revision = EXCLUDED.revision;
				END IF;
				RETURN NULL;
			END
			$$ LANGUAGE plpgsql`, model.ArticleStatusPublished),
			`DROP TRIGGER IF EXISTS knowledge_articles_bm25_revision ON knowledge_articles`,
			`CREATE TRIGGER knowledge_articles_bm25_revision
				AFTER INSERT OR UPDATE OF status, process_status, serving_previous_index, title, tags, article_type, source_type, content OR DELETE
				ON knowledge_articles FOR EACH ROW EXECUTE FUNCTION record_knowledge_bm25_change()`,
		} {
			if err := tx.Exec(statement).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("初始化 BM25 索引版本失败: %w", err)
	}
	return nil
}

// AutoSeed 加载种子数据（角色/用户/菜单）。LLM/系统配置从 .env 读取，不入库。
// 通过检查 roles 表判断是否已加载，避免重复执行。
func AutoSeed(db *gorm.DB) error {
	var count int64
	if err := db.Table("roles").Count(&count).Error; err != nil {
		return fmt.Errorf("检查种子数据失败: %w", err)
	}
	if count > 0 {
		return nil
	}

	path := "./migrations/seed_essential.sql"
	sqlBytes, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取种子数据文件 %s: %w", path, err)
	}

	if err := db.Exec(string(sqlBytes)).Error; err != nil {
		return fmt.Errorf("加载种子数据失败: %w", err)
	}

	return nil
}
