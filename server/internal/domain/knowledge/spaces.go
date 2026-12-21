package knowledge

import (
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"
	"cognik/internal/shared/pkg/identity"
	"cognik/internal/shared/pkg/response"
	"context"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"
)

func libraryScope(k model.KnowledgeBase) string {
	if k.OwnerID != nil {
		return "personal"
	}
	if k.OrganizationID != nil {
		return "organization"
	}
	return "shared"
}

func (h *KnowledgeHandler) OpenPersonal(c *gin.Context) {
	user, ok := getCurrentUserID(c)
	if !ok || user <= 0 {
		c.AbortWithStatus(403)
		return
	}
	ctx := c.Request.Context()
	var result model.KnowledgeBase
	err := h.svc.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		kb := model.KnowledgeBase{OwnerID: &user, PersonalKey: &user, CreatedBy: user, Name: "个人知识库", TextOnly: true, RAGWorkspaceSlug: "personal-" + uuid.NewString()}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "personal_key"}}, DoNothing: true}).Create(&kb).Error; err != nil {
			return err
		}
		return tx.Where("personal_key=? AND owner_id=?", user, user).Take(&result).Error
	})
	if err != nil {
		handleServiceError(c, err)
		return
	}
	response.Success(c, gin.H{"id": result.ID, "name": result.Name, "scope": "personal"})
}

func (h *KnowledgeHandler) personal(c *gin.Context) (*model.KnowledgeBase, bool) {
	id, ok := parseID(c, "kb_id")
	if !ok {
		return nil, false
	}
	ctx := c.Request.Context()
	kb, err := h.svc.repo.FindKBByID(ctx, id)
	if err != nil || kb.OwnerID == nil || *kb.OwnerID != identity.UserID(ctx) {
		response.Error(c, errcode.ErrNotFound, "个人库不可用")
		return nil, false
	}
	return kb, true
}

func (h *KnowledgeHandler) PrivateAssets(c *gin.Context) {
	kb, ok := h.personal(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	var asset model.PrivateAsset
	var list []model.PrivateAsset
	id := c.Param("asset")
	if id != "" && uuid.Validate(id) != nil {
		c.AbortWithStatus(404)
		return
	}
	if c.Request.Method == http.MethodPost {
		const limit = 8 << 20
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit+65536)
		f, header, err := c.Request.FormFile("file")
		if err != nil {
			c.AbortWithStatus(400)
			return
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err != nil || len(data) == 0 || len(data) > limit || len(header.Filename) > 255 || !utf8.ValidString(header.Filename) || strings.ContainsAny(header.Filename, "/\\\r\n\x00") {
			c.AbortWithStatus(400)
			return
		}
		asset = model.PrivateAsset{ID: uuid.NewString(), KBID: kb.ID, Data: data, Name: header.Filename}
	}
	err := h.svc.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		if asset.ID != "" {
			return tx.Create(&asset).Error
		}
		query := tx.Where("kb_id=?", kb.ID)
		if id != "" {
			return query.Take(&asset, "id=?", id).Error
		}
		return query.Select("id", "name", "created_at").Order("created_at DESC").Limit(100).Find(&list).Error
	})
	if err != nil {
		c.AbortWithStatus(404)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	if id != "" {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": asset.Name}))
		c.Data(200, "application/octet-stream", asset.Data)
		return
	}
	if asset.ID != "" {
		response.Success(c, asset)
		return
	}
	response.Success(c, list)
}

func (h *KnowledgeHandler) PersonalNote(c *gin.Context) {
	kb, ok := h.personal(c)
	if !ok {
		return
	}
	var req struct {
		Title   string
		Content string
		Version int64
	}
	var old *model.KnowledgeArticle
	if c.Param("note") != "" {
		id, ok := parseID(c, "note")
		if !ok {
			return
		}
		a, err := h.svc.repo.FindArticleByID(c.Request.Context(), id)
		if err != nil || a.KBID != kb.ID || a.Status != model.ArticleStatusPublished || a.ProcessStatus != "completed" {
			response.Error(c, errcode.ErrNotFound, "笔记不可用")
			return
		}
		if c.Request.Method == "GET" {
			c.Header("Cache-Control", "private, no-store")
			response.Success(c, gin.H{"id": id, "title": a.Title, "content": a.Content, "version": a.ProcessingVersion})
			return
		}
		old = a
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2<<20)
	if c.ShouldBindJSON(&req) != nil {
		c.AbortWithStatus(400)
		return
	}
	if old != nil {
		if req.Version != old.ProcessingVersion {
			response.Error(c, errcode.ErrConflict, "笔记已变化，请重新读取")
			return
		}
		req.Title = old.Title
	}
	a, err := h.svc.saveNote(c.Request.Context(), kb, old, req.Title, req.Content, nil)
	if err != nil {
		handleServiceError(c, err)
		return
	}
	response.Success(c, gin.H{"id": a.ID, "version": a.ProcessingVersion})
}

// 个人库直接发布纯文本。索引、正文和同步基线在同一事务内提交。
func (s *KnowledgeService) saveNote(ctx context.Context, kb *model.KnowledgeBase, old *model.KnowledgeArticle, title, body string, link func(*gorm.DB, int64) error) (*model.KnowledgeArticle, error) {
	title = strings.TrimSpace(title)
	if kb.OwnerID == nil || *kb.OwnerID != identity.UserID(ctx) || title == "" || utf8.RuneCountInString(title) > 255 || strings.TrimSpace(body) == "" || len(body) > 1<<20 || !utf8.ValidString(body) {
		return nil, errcode.AppError{Code: errcode.ErrParam, Message: "请检查个人库、标题和正文（最多 1 MiB）"}
	}
	if s.processor == nil || s.store == nil {
		return nil, errcode.AppError{Code: errcode.ErrRAGUnavailable, Message: "索引服务不可用"}
	}
	a := model.KnowledgeArticle{KBID: kb.ID, Title: title, Content: body, CreatedBy: *kb.OwnerID, Status: model.ArticleStatusPublished, ArticleType: "guide", Tags: []byte("[]"), ProcessStatus: "completed", ProcessingVersion: 1}
	if old != nil {
		a.ID = old.ID
		a.ProcessingVersion = old.ProcessingVersion + 1
	}
	err := s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		if old == nil {
			if err := tx.Create(&a).Error; err != nil {
				return err
			}
		}
		// 分块哈希依赖真实文章 ID。个人笔记始终本地分块，不做额外网络请求。
		words, chunks, err := s.processor.PrepareRevision(ctx, a.ID, kb.ID, formatArticleText(title, body), "", func(context.Context, int64) (bool, error) { return false, nil })
		if err != nil {
			return err
		}
		a.WordCount = words
		a.ChunkCount = len(chunks)
		if old == nil {
			if err := tx.Model(&a).Updates(map[string]any{"chunk_count": len(chunks), "word_count": words}).Error; err != nil {
				return err
			}
		} else {
			result := tx.Model(&model.KnowledgeArticle{}).Where("id=? AND kb_id=? AND status=? AND processing_version=? AND updated_at=? AND process_status='completed'", a.ID, kb.ID, a.Status, old.ProcessingVersion, old.UpdatedAt).Updates(map[string]any{"content": body, "processing_version": a.ProcessingVersion, "chunk_count": a.ChunkCount, "word_count": words, "minio_path": ""})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return gorm.ErrRecordNotFound
			}
			if err := tx.Create(&model.ArticleRevision{ArticleID: a.ID, Version: old.ProcessingVersion, Content: old.Content, Evidence: []byte("[]")}).Error; err != nil {
				return err
			}
		}

		if err := s.store.ReplaceVectorsWithTx(ctx, tx, a.ID, chunks); err != nil {
			return err
		}
		if link != nil {
			return link(tx, a.ID)
		}
		return nil
	})

	return &a, err
}
