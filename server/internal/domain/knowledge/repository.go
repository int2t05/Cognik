// Package knowledge 知识库领域数据访问与 HTTP 处理。
//
// repository.go 封装 knowledge_bases / knowledge_articles / knowledge_chunks 表 CRUD。
package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"cognik/internal/rag"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/dbutil"
	"cognik/internal/shared/pkg/errcode"
	"cognik/internal/shared/pkg/identity"

	"github.com/jackc/pgx/v5/pgtype"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	errAgentDraftGone          = errors.New("原草稿已删除")
	errAgentDraftTitleConflict = errors.New("文章标题已存在")
)

// KnowledgeRepo 知识库数据访问
type KnowledgeRepo struct {
	db *gorm.DB
}

// NewKnowledgeRepo 创建 KnowledgeRepo 实例
func NewKnowledgeRepo(db *gorm.DB) *KnowledgeRepo {
	return &KnowledgeRepo{db: db}
}

// PublishedBM25Documents 从同一数据库快照读取当前可检索的分块及文章元数据。
func (r *KnowledgeRepo) PublishedBM25Documents(ctx context.Context, kbID int64) ([]rag.BM25Document, error) {
	return r.publishedBM25Documents(ctx, kbID, nil)
}

// BM25Revision 读取已提交的索引版本，知识库不存在时返回 -1。
func (r *KnowledgeRepo) BM25Revision(ctx context.Context, kbID int64) (int64, error) {
	var revision int64
	err := r.visibleBases(ctx).Select("bm25_revision").Where("id = ?", kbID).Row().Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	return revision, err
}

// BM25Snapshot 从同一事务快照读取版本、变更文章和分块，包括已删除文章的 ID。
func (r *KnowledgeRepo) BM25Snapshot(ctx context.Context, kbID int64, since *int64) (rag.BM25Snapshot, error) {
	var snapshot rag.BM25Snapshot
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		repo := NewKnowledgeRepo(tx)
		revision, err := repo.BM25Revision(ctx, kbID)
		snapshot.Revision = revision
		if err != nil || revision < 0 {
			return err
		}
		if since != nil {
			err := tx.Table("knowledge_bm25_changes").Where("kb_id = ? AND revision > ?", kbID, *since).
				Pluck("article_id", &snapshot.ArticleIDs).Error
			if err != nil || len(snapshot.ArticleIDs) == 0 {
				return err
			}
		}
		snapshot.Documents, err = repo.publishedBM25Documents(ctx, kbID, snapshot.ArticleIDs)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return snapshot, err
}

func (r *KnowledgeRepo) publishedBM25Documents(ctx context.Context, kbID int64, articleIDs []int64) ([]rag.BM25Document, error) {
	query := r.db.WithContext(ctx).Table("knowledge_chunks AS kc").
		Select(`kc.id, kc.article_id, kc.content, kc.chunk_index, `+model.FullArticleBodySQL+`,
			ka.tags, ka.title, ka.source_type, COALESCE(ka.article_type, '')`).
		Joins("JOIN knowledge_articles AS ka ON ka.id = kc.article_id AND ka.kb_id = kc.kb_id").
		Where("kc.kb_id IN (?)", r.visibleBases(ctx).Select("id")).
		Where("kc.kb_id = ? AND ka.status = ? AND (ka.process_status = 'completed' OR ka.serving_previous_index)", kbID, model.ArticleStatusPublished)
	if len(articleIDs) > 0 {
		// 用单个数组参数读取同一快照，避免批量变更超出 PostgreSQL 参数上限。
		query = query.Where("kc.article_id = ANY(?::bigint[])", pgtype.Array[int64]{
			Elements: articleIDs, Dims: []pgtype.ArrayDimension{{Length: int32(len(articleIDs)), LowerBound: 1}}, Valid: true,
		})
	}
	rows, err := query.Order("kc.id").Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var docs []rag.BM25Document
	for rows.Next() {
		var rawTags []byte
		var source int16
		doc := rag.BM25Document{KBID: kbID}
		if err := rows.Scan(&doc.ChunkID, &doc.ArticleID, &doc.Content, &doc.ChunkIndex, &doc.FullBody,
			&rawTags, &doc.Title, &source, &doc.ArticleType); err != nil {
			return nil, err
		}
		if len(rawTags) > 0 {
			if err := json.Unmarshal(rawTags, &doc.Tags); err != nil {
				return nil, fmt.Errorf("读取文章 %d 的标签: %w", doc.ArticleID, err)
			}
		}
		doc.Source = model.ArticleSourceTypeText(source)
		docs = append(docs, doc)
	}
	return docs, rows.Err()
}

// =============================================================================
// KnowledgeBase
// =============================================================================

func (r *KnowledgeRepo) CreateKB(ctx context.Context, kb *model.KnowledgeBase) error {
	return r.db.WithContext(ctx).Create(kb).Error
}

// visibleBases 目录和按 ID 查询共用同一条件。没有账号时只可读取共享库。
func (r *KnowledgeRepo) visibleBases(ctx context.Context) *gorm.DB {
	db := r.db.WithContext(ctx).Model(&model.KnowledgeBase{})
	shared := "owner_id IS NULL AND organization_id IS NULL"
	if bound, ok := identity.Library(ctx); ok {
		if bound == 0 {
			return db.Where(shared)
		}
		db = db.Where("id = ?", bound)
	}
	if id := identity.UserID(ctx); id > 0 {
		return db.Where("("+shared+" OR owner_id = ? OR (owner_id IS NULL AND organization_id IN (SELECT role_id FROM user_roles JOIN roles ON roles.id=user_roles.role_id WHERE user_id=? AND roles.is_system=false)))", id, id)
	}
	return db.Where(shared)
}

func (r *KnowledgeRepo) visibleArticles(ctx context.Context) *gorm.DB {
	return r.db.WithContext(ctx).Model(&model.KnowledgeArticle{}).Where("kb_id IN (?)", r.visibleBases(ctx).Select("id"))
}

func (r *KnowledgeRepo) FindKBByID(ctx context.Context, id int64) (*model.KnowledgeBase, error) {
	var kb model.KnowledgeBase
	err := r.visibleBases(ctx).Where("id = ?", id).First(&kb).Error
	if err != nil {
		return nil, err
	}
	return &kb, nil
}

func (r *KnowledgeRepo) UpdateKB(ctx context.Context, kb *model.KnowledgeBase) error {
	// Save 在零行更新时可能回退为插入，不能用于已删除或无权访问的库。
	q := r.visibleBases(ctx).Where("id = ?", kb.ID)
	if !kb.UpdatedAt.IsZero() {
		q = q.Where("updated_at = ?", kb.UpdatedAt)
	}
	result := q.Select("name", "description", "embedding_model", "vector_dimension", "text_only", "updated_at").Updates(kb)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// ListKBNames 读取 Agent 选择知识库所需的名称和编号。
func (r *KnowledgeRepo) ListKBNames(ctx context.Context) ([]model.KnowledgeBase, error) {
	var bases []model.KnowledgeBase
	err := r.visibleBases(ctx).Select("id", "name").Order("id ASC").Find(&bases).Error
	return bases, err
}

func (r *KnowledgeRepo) ListKBs(ctx context.Context, keyword string) ([]model.KnowledgeBase, error) {
	var kbs []model.KnowledgeBase
	query := r.visibleBases(ctx).Order("id ASC")
	if keyword != "" {
		like := "%" + dbutil.EscapeLike(keyword) + "%"
		query = query.Where("name ILIKE ? ESCAPE '\\' OR description ILIKE ? ESCAPE '\\'", like, like)
	}
	err := query.Find(&kbs).Error
	if err != nil {
		return nil, err
	}
	if kbs == nil {
		kbs = []model.KnowledgeBase{}
	}
	return kbs, nil
}

func (r *KnowledgeRepo) CountArticlesByKB(ctx context.Context) (map[int64]int, error) {
	type row struct {
		KBID  int64
		Count int
	}
	var rows []row
	err := r.visibleArticles(ctx).
		Select("kb_id, COUNT(*) as count").
		Where("status != ?", model.ArticleStatusDisabled).
		Group("kb_id").
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	m := make(map[int64]int, len(rows))
	for _, r := range rows {
		m[r.KBID] = r.Count
	}
	return m, nil
}

// =============================================================================
// KnowledgeArticle
// =============================================================================

func (r *KnowledgeRepo) CreateArticle(ctx context.Context, article *model.KnowledgeArticle) error {
	return r.db.WithContext(ctx).Create(article).Error
}

// FindAgentDraftReceipt 按原账号、轮次和写入标识查找已提交的草稿凭证。
func (r *KnowledgeRepo) FindAgentDraftReceipt(ctx context.Context, claim model.AgentDraftReceipt) (model.AgentDraftReceipt, error) {
	var receipt model.AgentDraftReceipt
	err := r.db.WithContext(ctx).Where("operation_id = ? AND turn_id = ? AND created_by = ?",
		claim.OperationID, claim.TurnID, claim.CreatedBy).Take(&receipt).Error
	return receipt, err
}

// CreateAgentDraft 在一个事务内提交草稿与幂等凭证。
func (r *KnowledgeRepo) CreateAgentDraft(ctx context.Context, article *model.KnowledgeArticle, receipt model.AgentDraftReceipt) (bool, error) {
	var created bool
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claim := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "operation_id"}}, DoNothing: true}).Create(&receipt)
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected == 0 {
			previous, err := NewKnowledgeRepo(tx).FindAgentDraftReceipt(ctx, receipt)
			if err != nil {
				return err
			}
			if err := tx.Where("id = ? AND kb_id = ?", previous.ArticleID, article.KBID).Take(article).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return errAgentDraftGone
				}
				return err
			}
			return nil
		}
		// 同一知识库中不同 Agent 写入请求也按顺序检查标题。
		var kb model.KnowledgeBase
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&kb, article.KBID).Error; err != nil {
			return err
		}
		exists, err := NewKnowledgeRepo(tx).ExistsByTitle(ctx, article.KBID, article.Title, 0)
		if err != nil {
			return err
		}
		if exists {
			return errAgentDraftTitleConflict
		}
		if err := tx.Create(article).Error; err != nil {
			return err
		}
		article.MinioPath = minioBucket + "/" + articleFile(article.KBID, article.ID, false)
		if err := tx.Model(article).Update("minio_path", article.MinioPath).Error; err != nil {
			return err
		}
		if err := tx.Model(&receipt).Update("article_id", article.ID).Error; err != nil {
			return err
		}
		created = true
		return nil
	})
	return created, err
}

func (r *KnowledgeRepo) FindArticleByID(ctx context.Context, id int64) (*model.KnowledgeArticle, error) {
	var article model.KnowledgeArticle
	err := r.visibleArticles(ctx).Preload("KnowledgeBase").Where("id = ?", id).First(&article).Error
	if err != nil {
		return nil, err
	}
	return &article, nil
}

// UpdateArticle 更新可编辑的文章版本，正文写入与审核竞争同一行锁。
func (r *KnowledgeRepo) UpdateArticle(ctx context.Context, article *model.KnowledgeArticle, expectedStatus int16, storeDraft func(*gorm.DB) error) error {
	return r.updateArticleVersion(ctx, article, expectedStatus, map[string]any{
		"title": article.Title, "content": article.Content, "word_count": article.WordCount,
		"tags": article.Tags, "article_type": article.ArticleType, "status": article.Status,
		"minio_path": article.MinioPath, "processing_version": gorm.Expr("processing_version + 1"),
	}, storeDraft)
}

// updateArticleVersion 只提交调用方读取的文章版本，失败时回滚事务内的后续写入。
func (r *KnowledgeRepo) updateArticleVersion(ctx context.Context, article *model.KnowledgeArticle, expectedStatus int16, fields map[string]any, afterUpdate func(*gorm.DB) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.KnowledgeArticle{}).
			Where("id = ? AND status = ? AND updated_at = ?", article.ID, expectedStatus, article.UpdatedAt).
			Updates(fields)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return errcode.AppError{Code: errcode.ErrConflict, Message: "文章已变更，请刷新后重试"}
		}
		if afterUpdate != nil {
			return afterUpdate(tx)
		}
		return nil
	})
}

func (r *KnowledgeRepo) ListArticles(ctx context.Context, kbID int64, status int, sourceType int, processStatus string, keyword string, page, pageSize int) ([]model.KnowledgeArticle, int64, error) {
	var articles []model.KnowledgeArticle
	var total int64

	query := r.visibleArticles(ctx).Where("kb_id = ?", kbID).Preload("KnowledgeBase")
	if status >= 0 {
		query = query.Where("status = ?", status)
	}
	if sourceType > 0 {
		query = query.Where("source_type = ?", sourceType)
	}
	if processStatus != "" {
		query = query.Where("process_status = ?", processStatus)
	}
	if keyword != "" {
		query = query.Where("(title ILIKE ? OR tags::text ILIKE ?)", "%"+keyword+"%", "%"+keyword+"%")
	}

	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	if err := query.Offset(offset).Limit(pageSize).Order("id DESC").Find(&articles).Error; err != nil {
		return nil, 0, err
	}

	return articles, total, nil
}

// ListPublishedCatalog 直接分页查询发布目录所需字段。
func (r *KnowledgeRepo) ListPublishedCatalog(ctx context.Context, kbID int64, filter rag.MetaFilter, limit, offset int) ([]model.KnowledgeArticle, int64, error) {
	query := r.visibleArticles(ctx).
		Where("kb_id = ? AND status = ?", kbID, model.ArticleStatusPublished)
	if filter.ArticleType == "guide" {
		query = query.Where("(article_type = ? OR article_type = '' OR article_type IS NULL)", filter.ArticleType)
	} else if filter.ArticleType != "" {
		query = query.Where("article_type = ?", filter.ArticleType)
	}
	if len(filter.Tags) > 0 {
		query = query.Where("jsonb_typeof(tags) = 'array' AND jsonb_exists_any(tags, ?::text[])", pgtype.Array[string]{
			Elements: filter.Tags, Dims: []pgtype.ArrayDimension{{Length: int32(len(filter.Tags)), LowerBound: 1}}, Valid: true,
		})
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var articles []model.KnowledgeArticle
	err := query.Select("id", "title", "tags", "article_type").Order("id DESC").
		Offset(offset).Limit(limit).Find(&articles).Error
	return articles, total, err
}

func (r *KnowledgeRepo) PublishedByTitle(ctx context.Context, kbID int64, title string) ([]model.KnowledgeArticle, error) {
	var rows []model.KnowledgeArticle
	err := r.visibleArticles(ctx).Select("id", "content").
		Where("kb_id = ? AND title = ? AND status = ?", kbID, title, model.ArticleStatusPublished).
		Limit(2).Find(&rows).Error
	return rows, err
}

// ReadPublishedBodies 只读取指定库的已发布正文。摘要多取一个字符用于判断是否截断。
func (r *KnowledgeRepo) ReadPublishedBodies(ctx context.Context, kbID int64, ids []int64, maxChars int) ([]model.KnowledgeArticle, error) {
	query := r.visibleArticles(ctx).
		Where("kb_id = ? AND status = ? AND id IN ?", kbID, model.ArticleStatusPublished, ids)
	if maxChars > 0 && maxChars < math.MaxInt32 {
		query = query.Select("id, title, tags, status, minio_path, substr(content, 1, ?) AS content", maxChars+1)
	} else {
		query = query.Select("id, title, tags, status, minio_path, content")
	}
	var articles []model.KnowledgeArticle
	err := query.Find(&articles).Error
	return articles, err
}

// SubmitArticleReview 将当前草稿版本送审。
func (r *KnowledgeRepo) SubmitArticleReview(ctx context.Context, article *model.KnowledgeArticle) error {
	return r.updateArticleVersion(ctx, article, model.ArticleStatusDraft,
		map[string]any{"status": model.ArticleStatusReviewing}, nil)
}

// BeginArticlePublish 锁定同一版本的文章，仅在正文上传成功后提交发布状态。
func (r *KnowledgeRepo) BeginArticlePublish(ctx context.Context, article *model.KnowledgeArticle, publisherID int64, draftPath string, prepareFile func(*gorm.DB) error, guard func(*gorm.DB) error) (int64, error) {
	var rows int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if guard != nil {
			if err := guard(tx); err != nil {
				return err
			}
		}
		res := tx.Model(&model.KnowledgeArticle{}).
			Where("id = ? AND status = ? AND updated_at = ?", article.ID, article.Status, article.UpdatedAt).
			Updates(map[string]any{
				"status":                 model.ArticleStatusPublished,
				"published_by":           publisherID,
				"process_status":         "processing",
				"processing_version":     gorm.Expr("processing_version + 1"),
				"process_error":          "",
				"process_retry_count":    0,
				"serving_previous_index": false,
				"next_retry_at":          nil,
				"minio_path":             draftPath,
				"article_type":           article.ArticleType,
				"tags":                   article.Tags,
			})
		rows = res.RowsAffected
		if res.Error != nil || rows == 0 {
			return res.Error
		}
		return prepareFile(tx)
	})
	return rows, err
}

// UpdateArticleMinioPath 仅更新正文路径，避免覆盖其他字段。
func (r *KnowledgeRepo) UpdateArticleMinioPath(ctx context.Context, id int64, path string) error {
	return r.db.WithContext(ctx).Model(&model.KnowledgeArticle{}).Where("id = ?", id).
		Update("minio_path", path).Error
}

// WithArticleFilePath 锁住仍指向指定正文的文章，避免旧文件清理期间再次切换路径。
func (r *KnowledgeRepo) WithArticleFilePath(ctx context.Context, id int64, filePath string, run func() error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var article model.KnowledgeArticle
		err := tx.Select("id").Where("id = ? AND minio_path = ?", id, filePath).
			Clauses(clause.Locking{Strength: "UPDATE"}).Take(&article).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return run()
	})
}

// UpdateArticleDisable 锁定当前发布版本后停用，保留已写入的向量。
func (r *KnowledgeRepo) UpdateArticleDisable(ctx context.Context, article *model.KnowledgeArticle, afterDisable func(*gorm.DB) error) error {
	return r.updateArticleVersion(ctx, article, model.ArticleStatusPublished, map[string]any{
		"status": model.ArticleStatusDisabled, "chunk_count": 0, "process_status": "",
		"process_error": "", "next_retry_at": nil, "serving_previous_index": false,
	}, afterDisable)
}

// UpdateArticleReview 写入审核结论，并在同一事务送达通知。
func (r *KnowledgeRepo) UpdateArticleReview(ctx context.Context, article *model.KnowledgeArticle, newStatus int16, reviewerID int64, comment string, afterReview func(*gorm.DB) error) error {
	return r.updateArticleVersion(ctx, article, model.ArticleStatusReviewing, map[string]any{
		"status": newStatus, "reviewed_by": reviewerID, "review_comment": comment,
	}, afterReview)
}

// indexJob 仅允许同一文章状态下的当前任务回写。
func (r *KnowledgeRepo) indexJob(ctx context.Context, article *model.KnowledgeArticle) *gorm.DB {
	return r.db.WithContext(ctx).Model(&model.KnowledgeArticle{}).
		Where("id = ? AND status = ? AND processing_version = ?", article.ID, article.Status, article.ProcessingVersion)
}

var activeProcessingStates = []string{"processing", "parsing", "chunking", "contextual", "embedding", "indexing"}

// UpdateProcessing 更新当前处理任务的状态或指标。
func (r *KnowledgeRepo) UpdateProcessing(ctx context.Context, article *model.KnowledgeArticle, fields map[string]any) (bool, error) {
	res := r.indexJob(ctx, article).Where("process_status IN ?", activeProcessingStates).Updates(fields)
	return res.RowsAffected > 0, res.Error
}

// WithIndexJob 锁住当前任务，防止向量提交或文件移动与版本切换交错。
func (r *KnowledgeRepo) WithIndexJob(ctx context.Context, article *model.KnowledgeArticle, states []string, run func(*gorm.DB, *model.KnowledgeArticle) error) (bool, error) {
	var applied bool
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current model.KnowledgeArticle
		err := NewKnowledgeRepo(tx).indexJob(ctx, article).Where("process_status IN ?", states).
			Clauses(clause.Locking{Strength: "UPDATE"}).Take(&current).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := run(tx, &current); err != nil {
			return err
		}
		applied = true
		return nil
	})
	return applied && err == nil, err
}

// ClaimArticleProcessing 检查快照版本，同一停滞任务进入 processing 时也只能被一个扫描器接管。
func (r *KnowledgeRepo) ClaimArticleProcessing(ctx context.Context, article *model.KnowledgeArticle) (int64, error) {
	claim := func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&model.KnowledgeArticle{}).
			Where("id = ? AND status = ? AND process_status = ? AND updated_at = ? AND processing_version = ?",
				article.ID, article.Status, article.ProcessStatus, article.UpdatedAt, article.ProcessingVersion).
			Updates(map[string]any{"process_status": "processing", "process_error": "", "next_retry_at": nil,
				"processing_version": gorm.Expr("processing_version + 1")})
	}
	if article.ServingPreviousIndex && article.SourceType == model.SourceTypeDeepResearch {
		ok, err := r.claimOnlineIndex(ctx, article, claim, nil)
		if ok {
			return 1, nil
		}
		return 0, err
	}
	res := claim(r.db.WithContext(ctx))
	return res.RowsAffected, res.Error
}

// BeginOnlineReindex 在同一事务保留旧索引可见性、登记任务版本和审计。
func (r *KnowledgeRepo) BeginOnlineReindex(ctx context.Context, article *model.KnowledgeArticle, afterClaim func(*gorm.DB) error) (bool, error) {
	return r.claimOnlineIndex(ctx, article, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&model.KnowledgeArticle{}).
			Where("id = ? AND status = ? AND process_status = 'completed' AND processing_version = ? AND updated_at = ?",
				article.ID, model.ArticleStatusPublished, article.ProcessingVersion, article.UpdatedAt).
			Where("EXISTS (SELECT 1 FROM knowledge_chunks WHERE article_id = knowledge_articles.id)").
			Updates(map[string]any{
				"serving_previous_index": true, "process_status": "processing",
				"process_error": "", "next_retry_at": nil, "process_retry_count": 0,
				"processing_version": gorm.Expr("processing_version + 1"),
			})
	}, afterClaim)
}

// 纯索引任务不改变正文。按工单、文章的顺序加锁，领取成功才同步关联版本。
func (r *KnowledgeRepo) claimOnlineIndex(ctx context.Context, article *model.KnowledgeArticle, claim func(*gorm.DB) *gorm.DB, afterClaim func(*gorm.DB) error) (bool, error) {
	var claimed bool
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ticket model.Ticket
		if article.SourceType == model.SourceTypeDeepResearch {
			if err := tx.Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("related_article_id=? AND related_kb_id=? AND source=? AND turbo_review='indexed' AND turbo_article_version=?", article.ID, article.KBID, model.TicketSourceTurbo, article.ProcessingVersion).
				Limit(1).Find(&ticket).Error; err != nil {
				return err
			}
		}
		result := claim(tx)
		claimed = result.RowsAffected > 0
		if result.Error != nil || !claimed {
			return result.Error
		}
		if ticket.ID != 0 {
			// 已生成的候选绑定旧版本，重新取证；人工暂停的工单保留空排期。
			if err := tx.Model(&ticket).UpdateColumns(map[string]any{
				"turbo_article_version": article.ProcessingVersion + 1, "turbo_claim": "",
				"turbo_ready_at": gorm.Expr("CASE WHEN turbo_ready_at IS NOT NULL AND (turbo_revision IS NOT NULL OR turbo_claim <> '') THEN now() ELSE turbo_ready_at END"),
				"turbo_revision": nil, "turbo_revision_result": "", "turbo_revision_at": nil,
			}).Error; err != nil {
				return err
			}
		}
		if afterClaim == nil {
			return nil
		}
		return afterClaim(tx)
	})
	return claimed && err == nil, err
}

// CompleteArticleProcessing 在向量替换的同一事务内提交文章计数和处理终态。
func (r *KnowledgeRepo) CompleteArticleProcessing(ctx context.Context, id int64, wordCount, chunkCount int) error {
	return r.db.WithContext(ctx).Model(&model.KnowledgeArticle{}).Where("id = ?", id).Updates(map[string]interface{}{
		"process_status":         "completed",
		"process_error":          "",
		"next_retry_at":          nil,
		"word_count":             wordCount,
		"chunk_count":            chunkCount,
		"serving_previous_index": false,
	}).Error
}

// ListArticlesForRetry 返回待入队、到期失败和停滞超过阈值的任务。
// stuckBefore 为阈值截止时刻（NOW - stuckThreshold），由调用方计算后传入，避免 PG timestamp-interval 参数类型问题。
func (r *KnowledgeRepo) ListArticlesForRetry(ctx context.Context, limit int, stuckBefore time.Time) ([]model.KnowledgeArticle, error) {
	var articles []model.KnowledgeArticle
	err := r.db.WithContext(ctx).Preload("KnowledgeBase").
		Where("status <> ?", model.ArticleStatusDisabled).
		Where(`((process_status IN ('processing','failed') AND next_retry_at <= NOW())
			OR (process_status IN ('processing','parsing','chunking','contextual','embedding','indexing')
				AND updated_at < ?))`, stuckBefore).
		Order("updated_at ASC").
		Limit(limit).
		Find(&articles).Error
	return articles, err
}

// ExistsByTitle 检查同 KB 下是否已存在相同标题的文章。
func (r *KnowledgeRepo) ExistsByTitle(ctx context.Context, kbID int64, title string, excludeID int64) (bool, error) {
	var count int64
	q := r.db.WithContext(ctx).Model(&model.KnowledgeArticle{}).
		Where("kb_id = ? AND title = ?", kbID, title)
	if excludeID > 0 {
		q = q.Where("id != ?", excludeID)
	}
	if err := q.Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// DeleteArticle 删除文章（含关联的 knowledge_chunks 向量数据）。
func (r *KnowledgeRepo) DeleteArticle(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var article model.KnowledgeArticle
		err := NewKnowledgeRepo(tx).visibleArticles(ctx).Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Take(&article, id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.Where("article_id = ?", id).Delete(&model.KnowledgeChunk{}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", id).Delete(&model.KnowledgeArticle{}).Error
	})
}

func (r *KnowledgeRepo) DeleteKB(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		repo := NewKnowledgeRepo(tx)
		// 与发布事务保持先文章、后库的锁顺序。提交前重新检查可见性。
		var lockedIDs []int64
		if err := repo.visibleArticles(ctx).Where("kb_id = ?", id).Order("id").Clauses(clause.Locking{Strength: "UPDATE"}).Pluck("id", &lockedIDs).Error; err != nil {
			return err
		}
		var kb model.KnowledgeBase
		if err := repo.visibleBases(ctx).Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Take(&kb, id).Error; err != nil {
			return err
		}
		if err := tx.Where("kb_id=?", id).Delete(&model.VaultLink{}).Error; err != nil {
			return err
		}
		if err := tx.Where("kb_id = ?", id).Delete(&model.KnowledgeChunk{}).Error; err != nil {
			return err
		}
		if err := tx.Where("kb_id = ?", id).Delete(&model.KnowledgeArticle{}).Error; err != nil {
			return err
		}
		if err := tx.Where("id = ?", id).Delete(&model.KnowledgeBase{}).Error; err != nil {
			return err
		}
		return nil
	})
}

// =============================================================================
// KnowledgeChunk
// =============================================================================

func (r *KnowledgeRepo) FindChunksByArticleID(ctx context.Context, articleID int64) ([]model.KnowledgeChunk, error) {
	var chunks []model.KnowledgeChunk
	err := r.db.WithContext(ctx).Where("kb_id IN (?)", r.visibleBases(ctx).Select("id")).Where("article_id = ?", articleID).Order("id ASC").Find(&chunks).Error
	if err != nil {
		return nil, err
	}
	if chunks == nil {
		chunks = []model.KnowledgeChunk{}
	}
	return chunks, nil
}
