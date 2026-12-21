// Package knowledge 知识库领域业务逻辑、数据访问与 HTTP 处理。
package knowledge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"cognik/internal/domain/system/audit"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/metrics"
	"cognik/internal/infra/storage"
	"cognik/internal/parser"
	"cognik/internal/rag"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/dto/response"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"
	"cognik/internal/shared/pkg/pathutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// allowedDocumentTypes 支持上传的文档格式白名单（图片格式仅 MinerU 引擎可解析，本地降级不支持）。
var allowedDocumentTypes = map[string]bool{
	"pdf": true, "docx": true, "xlsx": true, "pptx": true, "md": true, "txt": true,
	"jpg": true, "png": true, "gif": true, "bmp": true, "webp": true,
}

// 存储布局（单桶，扁平 md 文件 + 统一图片目录）：
//
//	cognik-documents/kb-{kbID}/{draft|published}/article-{id}.md   正文
//	cognik-documents/image/{hash}.{ext}                      图片（全局统一目录，内容寻址去重）
//
// 文件名使用文章 ID，避免标题清洗碰撞和改名后路径变化。
// 图片与文章解耦：任何文章/上下文都可通过 /api/v1/public/images/{name} 解析，无需 articleId。
const (
	minioBucket = "cognik-documents"
	// imageDir 图片全局统一目录名（桶下）。
	imageDir = "image"
	// articleAssetsDir 存放文章编辑器上传的附件。
	articleAssetsDir = "article-assets"
	// maxUploadFileCount 单次上传文件数上限，handler 校验与 GetUploadConfig 返回共用。
	maxUploadFileCount = 10
	// stuckProcessingThreshold 处理中文章停滞恢复阈值。defaultTaskTimeout=5min，2x 余量。
	// worker 崩溃/重启后，processing/parsing 等中间态文章超过此阈值由 scanner 重新拾取。
	stuckProcessingThreshold = 10 * time.Minute
)

// articleFile 返回文章正文在存储中的相对路径。
func articleFile(kbID, articleID int64, published bool) string {
	return fmt.Sprintf("%s/article-%d.md", articleFileDir(kbID, published), articleID)
}

// articleFileDir 返回文章 markdown 所在目录（kb-{kbID}/{draft|published}），用于 UploadFile 的 dir 参数。
func articleFileDir(kbID int64, published bool) string {
	if published {
		return fmt.Sprintf("kb-%d/published", kbID)
	}
	return fmt.Sprintf("kb-%d/draft", kbID)
}

// formatArticleText 正文前附 markdown 一级标题，写入存储和 embedding 时统一使用。
func formatArticleText(title, content string) string {
	return "# " + title + "\n\n" + content
}

// knowledgeRepo KnowledgeService 使用的仓库方法子集。
type knowledgeRepo interface {
	RevisionTransaction(ctx context.Context, run func(*gorm.DB) error) error
	FindKBByID(ctx context.Context, id int64) (*model.KnowledgeBase, error)
	FindArticleByID(ctx context.Context, id int64) (*model.KnowledgeArticle, error)
	CreateArticle(ctx context.Context, article *model.KnowledgeArticle) error
	CreateAgentDraft(ctx context.Context, article *model.KnowledgeArticle, receipt model.AgentDraftReceipt) (bool, error)
	FindAgentDraftReceipt(ctx context.Context, claim model.AgentDraftReceipt) (model.AgentDraftReceipt, error)
	UpdateArticle(ctx context.Context, article *model.KnowledgeArticle, expectedStatus int16, storeDraft func(*gorm.DB) error) error
	SubmitArticleReview(ctx context.Context, article *model.KnowledgeArticle) error
	UpdateArticleReview(ctx context.Context, article *model.KnowledgeArticle, newStatus int16, reviewerID int64, comment string, afterReview func(*gorm.DB) error) error
	UpdateArticleDisable(ctx context.Context, article *model.KnowledgeArticle, afterDisable func(*gorm.DB) error) error
	UpdateArticleMinioPath(ctx context.Context, id int64, path string) error
	WithArticleFilePath(ctx context.Context, id int64, filePath string, run func() error) error
	BeginArticlePublish(ctx context.Context, article *model.KnowledgeArticle, publisherID int64, draftPath string, prepareFile func(*gorm.DB) error, guard func(*gorm.DB) error) (int64, error)
	UpdateProcessing(ctx context.Context, article *model.KnowledgeArticle, fields map[string]any) (bool, error)
	WithIndexJob(ctx context.Context, article *model.KnowledgeArticle, states []string, run func(*gorm.DB, *model.KnowledgeArticle) error) (bool, error)
	ClaimArticleProcessing(ctx context.Context, article *model.KnowledgeArticle) (int64, error)
	BeginOnlineReindex(ctx context.Context, article *model.KnowledgeArticle, afterClaim func(*gorm.DB) error) (bool, error)
	ListArticlesForRetry(ctx context.Context, limit int, stuckBefore time.Time) ([]model.KnowledgeArticle, error)
	CreateKB(ctx context.Context, kb *model.KnowledgeBase) error
	UpdateKB(ctx context.Context, kb *model.KnowledgeBase) error
	DeleteKB(ctx context.Context, id int64) error
	DeleteArticle(ctx context.Context, id int64) error
	ExistsByTitle(ctx context.Context, kbID int64, title string, excludeID int64) (bool, error)
	ListKBs(ctx context.Context, keyword string) ([]model.KnowledgeBase, error)
	CountArticlesByKB(ctx context.Context) (map[int64]int, error)
	ListArticles(ctx context.Context, kbID int64, status int, sourceType int, processStatus string, keyword string, page, pageSize int) ([]model.KnowledgeArticle, int64, error)
	ListPublishedCatalog(ctx context.Context, kbID int64, filter rag.MetaFilter, limit, offset int) ([]model.KnowledgeArticle, int64, error)
	ReadPublishedBodies(ctx context.Context, kbID int64, ids []int64, maxChars int) ([]model.KnowledgeArticle, error)
	PublishedByTitle(ctx context.Context, kbID int64, title string) ([]model.KnowledgeArticle, error)
	FindChunksByArticleID(ctx context.Context, articleID int64) ([]model.KnowledgeChunk, error)
}

// userNameResolver 按 ID 列表批量查询用户名称（仅 id + real_name）。
type userNameResolver interface {
	FindByIDs(ctx context.Context, ids []int64) ([]model.User, error)
}

// knowledgeMsgNotifier 知识库消息通知接口（MessageService 的子集）。
type knowledgeMsgNotifier interface {
	NotifyKnowledgeReviewed(ctx context.Context, tx *gorm.DB, articleID int64, articleTitle string, userID int64, approved bool, comment string) error
}

// ticketCreator 工单创建接口（TicketService 的子集）。
// 用于上传文件 / LLM 元数据补全时自动提工单标记人工复核。nil-safe。
type ticketCreator interface {
	CreateSystemTicket(ctx context.Context, req request.SystemTicketRequest) error
}

// KnowledgeService 知识库管理服务。
//
// 所有依赖使用接口类型，消费者接口模式，依赖最小化。
type KnowledgeService struct {
	repo                  knowledgeRepo
	userNames             userNameResolver
	chunker               rag.TextChunker
	embedder              rag.TextEmbedder
	store                 adapter.VectorStore
	docParser             *parser.Parser
	processor             *rag.Processor
	storage               storage.StorageClient
	auditWriter           audit.AuditWriter
	onKBChanged           func(kbID int64) // 已提交的变更，触发发布目录重建
	defaultEmbeddingModel string           // 当前默认嵌入模型名
	msgSvc                knowledgeMsgNotifier
	maxUploadSize         int64             // 上传大小上限(字节)，由 config 注入
	metaCompleter         MetadataCompleter // 发布时 LLM 补全 type/tags（nil 时降级 guide）
	embeddingDimension    int               // 向量维度，创建 KB 时写入（由 config 注入）
	ticketCreator         ticketCreator     // 上传/补全时提工单（nil-safe，setter 注入）
	maxRetries            int               // 文档处理最大重试次数（默认 3）
	retryBaseDelay        time.Duration     // 重试退避基数（默认 30s，实际 30s * 2^count）
}

// KnowledgeServiceOption 函数选项模式——仅设置非零值，其余保持 nil。
type KnowledgeServiceOption func(*KnowledgeService)

// WithUserNames 设置用户名解析器（用于列表/详情填充 created_by_name 等字段）。
func WithUserNames(u userNameResolver) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.userNames = u }
}

// WithChunker 设置文本分块器（发布/启用文章时使用）。
func WithChunker(c rag.TextChunker) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.chunker = c }
}

// WithEmbedder 设置向量嵌入器（发布/启用文章时使用）。
func WithEmbedder(e rag.TextEmbedder) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.embedder = e }
}

// WithVectorStore 设置 pgvector 向量存储（发布/启用/停用/删除时使用）。
func WithVectorStore(vs adapter.VectorStore) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.store = vs }
}

// WithDocParser 设置文档解析器（上传时本地降级路径使用）。
func WithDocParser(dp *parser.Parser) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.docParser = dp }
}

// WithProcessor 设置文档异步处理器（上传时入队异步分块/embedding）。
func WithProcessor(p *rag.Processor) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.processor = p }
}

// WithStorage 设置对象存储客户端（上传时写入存储）。
func WithStorage(sc storage.StorageClient) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.storage = sc }
}

// WithAuditWriter 设置审计日志写入器（Publish/Disable 时写入审计记录）。
func WithAuditWriter(aw audit.AuditWriter) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.auditWriter = aw }
}

// WithOnKBChanged 设置发布目录刷新回调。
func WithOnKBChanged(fn func(kbID int64)) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.onKBChanged = fn }
}

// WithDefaultEmbeddingModel 设置全局默认 embedding 模型（KB 未配置时回退使用）。
func WithDefaultEmbeddingModel(model string) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.defaultEmbeddingModel = model }
}

// WithMessageNotifier 注入消息通知服务（审核结果通知文章作者）。
func WithMessageNotifier(msg knowledgeMsgNotifier) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.msgSvc = msg }
}

// WithMaxUploadSize 设置文档上传大小上限（字节，由 config 的 KB 值转换注入）。
func WithMaxUploadSize(bytes int64) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.maxUploadSize = bytes }
}

// SetMetadataCompleter 注入元数据补全器（setter 注入，晚于构造，复用 agent ChatModel）。
func (s *KnowledgeService) SetMetadataCompleter(mc MetadataCompleter) {
	s.metaCompleter = mc
}

// WithEmbeddingDimension 注入向量维度（创建 KB 时写入）。
func WithEmbeddingDimension(dim int) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.embeddingDimension = dim }
}

// WithMaxRetries 设置文档处理最大重试次数。
func WithMaxRetries(n int) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.maxRetries = n }
}

// WithRetryBaseDelay 设置重试退避基数。
func WithRetryBaseDelay(d time.Duration) KnowledgeServiceOption {
	return func(s *KnowledgeService) { s.retryBaseDelay = d }
}

// SetTicketCreator 注入工单创建器（setter 注入，解决初始化顺序：ticketService 晚于 knowledgeService 创建）。
func (s *KnowledgeService) SetTicketCreator(tc ticketCreator) {
	s.ticketCreator = tc
}

// AllowsEmbedding 在查询及排队任务执行前重新读取库设置，读取失败时禁止外发。
func (s *KnowledgeService) AllowsEmbedding(ctx context.Context, kbID int64) (bool, error) {
	kb, err := s.repo.FindKBByID(ctx, kbID)
	if err != nil {
		return false, err
	}
	return kb.OwnerID == nil && kb.OrganizationID == nil && !kb.TextOnly, nil
}

// validateKBEmbeddingConfig 校验当前默认嵌入模型与 KB 绑定的模型是否一致。
//
// 维度由 embeddingDimension 决定——所有 embedding 模型必须输出同维度向量。
// 不一致则拒绝操作，提示用户切换回原模型或更新 KB 配置。
func (s *KnowledgeService) validateKBEmbeddingConfig(kb *model.KnowledgeBase) error {
	defaultModel := s.activeEmbeddingModel()
	if kb.OwnerID == nil && kb.OrganizationID == nil && !kb.TextOnly && defaultModel != "" && kb.EmbeddingModel != "" && kb.EmbeddingModel != defaultModel {
		return errcode.AppError{Code: errcode.ErrParam, Message: fmt.Sprintf(
			"当前默认嵌入模型（%s）与知识库绑定的模型（%s）不一致，请切换回 %s 或更新知识库配置",
			defaultModel, kb.EmbeddingModel, kb.EmbeddingModel)}
	}
	return nil
}

// activeEmbeddingModel 读取索引客户端的现行配置，避免在线切换后继续绑定启动时的模型。
func (s *KnowledgeService) activeEmbeddingModel() string {
	if embedder, ok := s.embedder.(interface{ DefaultModel() string }); ok {
		return embedder.DefaultModel()
	}
	return s.defaultEmbeddingModel
}

// effectiveEmbeddingModel 返回 KB 配置的模型，空则回退到全局默认。
func (s *KnowledgeService) effectiveEmbeddingModel(kbModel string) string {
	active := s.activeEmbeddingModel()
	if active != "" && kbModel != "" {
		return kbModel
	}
	return active
}

// NewKnowledgeService 创建 KnowledgeService 实例（repo 必需，其余通过选项注入）。
func NewKnowledgeService(repo knowledgeRepo, opts ...KnowledgeServiceOption) *KnowledgeService {
	s := &KnowledgeService{repo: repo}
	for _, o := range opts {
		o(s)
	}
	return s
}

// =============================================================================
// KnowledgeBase
// =============================================================================

// isPgUniqueViolation 判断是否为 PostgreSQL 唯一约束冲突（SQLSTATE 23505）。
// 用于将数据库级别的唯一约束错误转换为用户友好的中文提示。
func isPgUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "23505")
}

// CreateKB 创建知识库（仅写 PostgreSQL）。
func (s *KnowledgeService) CreateKB(ctx context.Context, req request.CreateKBRequest, userID int64) error {
	if req.OrganizationID != nil {
		if err := s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
			return tx.Table("user_roles").Joins("JOIN roles ON roles.id=user_roles.role_id").Where("user_id=? AND role_id=? AND roles.is_system=false", userID, *req.OrganizationID).Take(&model.UserRole{}).Error
		}); err != nil {
			return errcode.AppError{Code: errcode.ErrParam, Message: "请指定自己所属的组织角色"}
		}
		req.TextOnly = true
	}
	slug := strings.TrimSpace(req.Name)
	if req.OrganizationID != nil {
		slug = "org-" + uuid.NewString()
	}
	if slug == "" {
		slug = fmt.Sprintf("kb-%d", time.Now().UnixNano())
	}
	// 绑定当前默认嵌入模型名。向量维度由 embeddingDimension 决定。
	embModel := req.EmbeddingModel
	if embModel == "" {
		embModel = s.activeEmbeddingModel()
	}
	kb := &model.KnowledgeBase{
		OrganizationID: req.OrganizationID, Name: req.Name,
		Description:      req.Description,
		RAGWorkspaceSlug: slug,
		TextOnly:         req.TextOnly,
		EmbeddingModel:   embModel,
		VectorDimension:  s.embeddingDimension,
		CreatedBy:        userID,
	}
	if err := s.repo.CreateKB(ctx, kb); err != nil {
		if isPgUniqueViolation(err) {
			return errcode.AppError{Code: errcode.ErrConflict, Message: "知识库名称已存在: " + req.Name}
		}
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "创建知识库失败: " + err.Error()}
	}
	return nil
}

// UpdateKB 更新知识库信息。
func (s *KnowledgeService) UpdateKB(ctx context.Context, id int64, req request.UpdateKBRequest) error {
	kb, err := s.repo.FindKBByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errcode.AppError{Code: errcode.ErrNotFound, Message: "知识库不存在"}
		}
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "查询知识库失败: " + err.Error()}
	}
	kb.Name = req.Name
	kb.Description = req.Description
	if libraryScope(*kb) != "shared" {
		kb.TextOnly = true
	} else if req.TextOnly != nil {
		kb.TextOnly = *req.TextOnly
	}
	if req.EmbeddingModel != "" {
		kb.EmbeddingModel = req.EmbeddingModel
	}
	if req.VectorDimension > 0 {
		kb.VectorDimension = req.VectorDimension
	}
	if err := s.repo.UpdateKB(ctx, kb); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errcode.AppError{Code: errcode.ErrConflict, Message: "知识库已变化，请刷新后重试"}
		}
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "更新知识库失败: " + err.Error()}
	}
	return nil
}

// DeleteKB 在同一事务删除分块、文章和知识库，失败时仍能检索原文。
func (s *KnowledgeService) DeleteKB(ctx context.Context, id int64) error {
	_, err := s.repo.FindKBByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errcode.AppError{Code: errcode.ErrNotFound, Message: "知识库不存在"}
		}
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "查询知识库失败: " + err.Error()}
	}

	return s.repo.DeleteKB(ctx, id)
}

// ListKBs 列出全部知识库（含文章数量统计）。
func (s *KnowledgeService) ListKBs(ctx context.Context, keyword string) ([]response.KBResponse, error) {
	kbs, err := s.repo.ListKBs(ctx, keyword)
	if err != nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "查询知识库列表失败: " + err.Error()}
	}

	// 批量获取文章数量，避免 N+1 查询
	counts := map[int64]int{}
	if s.repo != nil {
		var countErr error
		counts, countErr = s.repo.CountArticlesByKB(ctx)
		if countErr != nil {
			slog.Warn("批量获取文章计数失败，所有 KB 计数将显示为 0", "error", countErr)
		}
	}

	result := make([]response.KBResponse, len(kbs))
	for i, kb := range kbs {
		result[i] = response.KBResponse{Scope: libraryScope(kb),
			ID:              kb.ID,
			Name:            kb.Name,
			Description:     kb.Description,
			TextOnly:        kb.TextOnly,
			EmbeddingModel:  kb.EmbeddingModel,
			VectorDimension: kb.VectorDimension,
			ArticleCount:    counts[kb.ID],
			CreatedBy:       kb.CreatedBy,
			CreatedAt:       kb.CreatedAt.Format("2006-01-02 15:04:05"),
			UpdatedAt:       kb.UpdatedAt.Format("2006-01-02 15:04:05"),
		}
	}
	return result, nil
}

// =============================================================================
// KnowledgeArticle CRUD
// =============================================================================

// checkTitleUnique 同 KB 下标题不可重复。
func (s *KnowledgeService) checkTitleUnique(ctx context.Context, kbID int64, title string, excludeID int64) error {
	exists, err := s.repo.ExistsByTitle(ctx, kbID, title, excludeID)
	if err != nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "检查标题唯一性失败: " + err.Error()}
	}
	if exists {
		return errcode.AppError{Code: errcode.ErrConflict, Message: "文章标题已存在: " + title}
	}
	return nil
}

// findArticle 查询文章，GORM ErrRecordNotFound 自动转为 AppError。
func (s *KnowledgeService) findArticle(ctx context.Context, id int64) (*model.KnowledgeArticle, error) {
	article, err := s.repo.FindArticleByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "文章不存在"}
		}
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "查询文章失败: " + err.Error()}
	}
	return article, nil
}

// CreateArticle 创建知识文章（草稿状态），返回创建后的文章（含自动生成的 ID）。
func (s *KnowledgeService) CreateArticle(ctx context.Context, req request.CreateArticleRequest, userID int64) (*model.KnowledgeArticle, error) {
	return s.createArticle(ctx, req, userID, nil)
}

// CreateAgentDraft 保存当前账号和轮次的调研草稿，重放返回已提交的业务记录。
func (s *KnowledgeService) CreateAgentDraft(ctx context.Context, req request.CreateArticleRequest, userID int64, turnID, operationID string) (*model.KnowledgeArticle, error) {
	if userID <= 0 || uuid.Validate(turnID) != nil || len(operationID) != 64 {
		return nil, errcode.AppError{Code: errcode.ErrParam, Message: "缺少有效的草稿写入凭证"}
	}
	req.SourceType = model.SourceTypeDeepResearch
	return s.createArticle(ctx, req, userID, &model.AgentDraftReceipt{OperationID: operationID, TurnID: turnID, CreatedBy: userID})
}

// CreateTurboDraft 将草稿和凭证加入消费工单的事务，发布时由正文生成文件。
func (s *KnowledgeService) CreateTurboDraft(ctx context.Context, tx *gorm.DB, req request.CreateArticleRequest, userID int64, turnID, operationID string) (*model.KnowledgeArticle, error) {
	repo := NewKnowledgeRepo(tx)
	kb, err := repo.FindKBByID(ctx, req.KBID)
	if err != nil {
		return nil, err
	}
	if err := s.validateKBEmbeddingConfig(kb); err != nil {
		return nil, err
	}
	req.SourceType = model.SourceTypeDeepResearch
	article := newDraft(req, userID)
	_, err = repo.CreateAgentDraft(ctx, article, model.AgentDraftReceipt{OperationID: operationID, TurnID: turnID, CreatedBy: userID})
	return article, err
}

// AgentDraftArticleID 从提交凭证返回原文章 ID。文章随后被删除时仍可核实原写入。
func (s *KnowledgeService) AgentDraftArticleID(ctx context.Context, userID int64, turnID, operationID string) (int64, error) {
	if userID <= 0 || uuid.Validate(turnID) != nil || len(operationID) != 64 {
		return 0, nil
	}
	receipt, err := s.repo.FindAgentDraftReceipt(ctx, model.AgentDraftReceipt{CreatedBy: userID, TurnID: turnID, OperationID: operationID})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	return receipt.ArticleID, err
}

func (s *KnowledgeService) createArticle(ctx context.Context, req request.CreateArticleRequest, userID int64, receipt *model.AgentDraftReceipt) (*model.KnowledgeArticle, error) {
	kb, err := s.repo.FindKBByID(ctx, req.KBID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "知识库不存在"}
		}
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "查询知识库失败: " + err.Error()}
	}
	if err := s.validateKBEmbeddingConfig(kb); err != nil {
		return nil, err
	}

	if receipt == nil {
		if err := s.checkTitleUnique(ctx, req.KBID, req.Title, 0); err != nil {
			return nil, err
		}
	}

	article := newDraft(req, userID)
	if receipt != nil {
		created, err := s.repo.CreateAgentDraft(ctx, article, *receipt)
		if errors.Is(err, errAgentDraftTitleConflict) || errors.Is(err, errAgentDraftGone) {
			return nil, errcode.AppError{Code: errcode.ErrConflict, Message: err.Error()}
		}
		if err != nil {
			return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "保存调研草稿失败"}
		}
		if !created {
			return article, nil
		}
	} else if err := s.repo.CreateArticle(ctx, article); err != nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "创建文章失败: " + err.Error()}
	}

	// 先建后设路径：CreateArticle 拿到 ID 后再构造存储路径，避免 ID=0 缺陷。
	fileKey := articleFile(req.KBID, article.ID, false)
	if receipt == nil {
		article.MinioPath = minioBucket + "/" + fileKey
		if err := s.repo.UpdateArticleMinioPath(ctx, article.ID, article.MinioPath); err != nil {
			slog.Warn("更新文章存储路径失败", "article_id", article.ID, "error", err)
		}
	}
	// 同步写入文件（文件为真相源，确保返回前文件已落盘）。
	if err := s.uploadArticleFileSync(ctx, minioBucket, fileKey, formatArticleText(req.Title, req.Content), nil); err != nil {
		slog.Warn("同步写入文章文件失败，Content 仍存 DB 可回填", "article_id", article.ID, "error", err)
	}
	return article, nil
}

func newDraft(req request.CreateArticleRequest, userID int64) *model.KnowledgeArticle {
	sourceType := req.SourceType
	if sourceType == 0 {
		sourceType = model.SourceTypeManual
	}
	return &model.KnowledgeArticle{
		KBID: req.KBID, Title: req.Title, Content: req.Content, SourceType: sourceType,
		ArticleType: req.ArticleType, Tags: marshalTags(req.Tags), Status: model.ArticleStatusDraft,
		CreatedBy: userID, WordCount: len([]rune(req.Content)),
	}
}

// UpdateArticle 更新文章（仅草稿/驳回/停用状态可编辑）。
func (s *KnowledgeService) UpdateArticle(ctx context.Context, id int64, req request.UpdateArticleRequest) error {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return err
	}
	if article.Status != model.ArticleStatusDraft && article.Status != model.ArticleStatusRejected && article.Status != model.ArticleStatusDisabled {
		return errcode.AppError{Code: errcode.ErrParam, Message: "仅草稿、驳回和停用状态可编辑"}
	}

	// 标题变更时检查唯一性（防止 slug 冲突）
	if req.Title != article.Title {
		if err := s.checkTitleUnique(ctx, article.KBID, req.Title, id); err != nil {
			return err
		}
	}

	expectedStatus := article.Status
	newStatus := expectedStatus
	if expectedStatus == model.ArticleStatusDisabled {
		newStatus = model.ArticleStatusDraft
	}
	article.Title = req.Title
	article.Content = req.Content
	article.WordCount = len([]rune(req.Content))
	article.Tags = marshalTags(req.Tags)
	if req.ArticleType != "" {
		article.ArticleType = req.ArticleType
	}
	article.Status = newStatus
	draftFile := articleFile(article.KBID, article.ID, false)
	article.MinioPath = minioBucket + "/" + draftFile
	return s.repo.UpdateArticle(ctx, article, expectedStatus, func(_ *gorm.DB) error {
		if err := s.uploadArticleFileSync(ctx, minioBucket, draftFile, formatArticleText(req.Title, req.Content), nil); err != nil {
			return errcode.AppError{Code: errcode.ErrStorageUnavailable, Message: "保存草稿正文失败"}
		}
		return nil
	})
}

// SubmitReview 提交审核（草稿→待审核）。
func (s *KnowledgeService) SubmitReview(ctx context.Context, id int64, userID int64) error {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return err
	}
	if article.Status != model.ArticleStatusDraft {
		return errcode.AppError{Code: errcode.ErrParam, Message: "仅草稿状态可提交审核"}
	}
	return s.repo.SubmitArticleReview(ctx, article)
}

// Review 审核文章（待审核→已通过/已驳回，精确字段更新避免脏写）。
func (s *KnowledgeService) Review(ctx context.Context, id int64, reviewerID int64, req request.ReviewRequest) error {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return err
	}
	if article.Status != model.ArticleStatusReviewing {
		return errcode.AppError{Code: errcode.ErrParam, Message: "仅待审核状态可审核"}
	}
	status, comment := model.ArticleStatusApproved, ""
	if !req.Approved {
		if strings.TrimSpace(req.ReviewComment) == "" {
			return errcode.AppError{Code: errcode.ErrParam, Message: "驳回时必须填写审核意见"}
		}
		status, comment = model.ArticleStatusRejected, req.ReviewComment
	}
	return s.repo.UpdateArticleReview(ctx, article, status, reviewerID, comment, func(tx *gorm.DB) error {
		if s.auditWriter != nil {
			if err := s.auditWriter.WriteWithTx(ctx, tx, reviewerID, "knowledge.review", "knowledge_article", id, fmt.Sprintf(`{"approved":%t}`, req.Approved)); err != nil {
				return err
			}
		}
		if s.msgSvc != nil {
			return s.msgSvc.NotifyKnowledgeReviewed(ctx, tx, id, article.Title, article.CreatedBy, req.Approved, comment)
		}
		return nil
	})
}

// =============================================================================
// Publish / Disable / Enable
// =============================================================================

// Publish 发布文章——分块→embedding→pgvector 写入（CAS 防并发重复发布）。
func (s *KnowledgeService) Publish(ctx context.Context, id int64, publisherID int64) error {
	if s.chunker == nil || s.embedder == nil || s.store == nil {
		return errcode.AppError{Code: errcode.ErrRAGUnavailable, Message: "RAG 管道未初始化（chunker/embedder/store 为空）"}
	}

	article, err := s.findArticle(ctx, id)
	if err != nil {
		return err
	}
	if article.Status != model.ArticleStatusApproved {
		return errcode.AppError{Code: errcode.ErrParam, Message: "仅已审核通过的文章可发布"}
	}

	return s.republishFromApproved(ctx, article, publisherID, nil, nil)
}

// ReviewTurboDraft 提交指定草稿版本的独立复核结果。
func (s *KnowledgeService) ReviewTurboDraft(ctx context.Context, tx *gorm.DB, article *model.KnowledgeArticle, content string, approved bool) error {
	status, comment := model.ArticleStatusRejected, "Turbo 复核未通过，需核查正文与来源"
	if approved {
		status, comment = model.ArticleStatusApproved, "Turbo 已复核正文与来源"
	}
	return NewKnowledgeRepo(tx).updateArticleVersion(ctx, article, model.ArticleStatusDraft,
		map[string]any{"status": status, "reviewed_by": 0, "review_comment": comment, "content": content,
			"word_count": len([]rune(content))}, func(tx *gorm.DB) error {
			if s.auditWriter == nil {
				return nil
			}
			return s.auditWriter.WriteWithTx(ctx, tx, 0, "knowledge.turbo.review", "knowledge_article", article.ID, fmt.Sprintf(`{"approved":%t}`, approved))
		})
}

// PublishTurboApproved 复用标准发布管道，在提交前确认任务仍具备发布权。
func (s *KnowledgeService) PublishTurboApproved(ctx context.Context, article *model.KnowledgeArticle, guard func(*gorm.DB) error, onIndexed func()) error {
	if article.Status != model.ArticleStatusApproved {
		return errcode.AppError{Code: errcode.ErrConflict, Message: "Turbo 草稿状态已变更"}
	}
	return s.republishFromApproved(ctx, article, 0, guard, onIndexed)
}

// republishFromApproved 上传正文到存储并入队异步处理（分块→embedding→pgvector）。Publish/Enable 共用。
func (s *KnowledgeService) republishFromApproved(ctx context.Context, article *model.KnowledgeArticle, publisherID int64, guard func(*gorm.DB) error, onIndexed func()) error {
	if s.chunker == nil || s.embedder == nil || s.store == nil {
		return errcode.AppError{Code: errcode.ErrRAGUnavailable, Message: "RAG 服务未初始化（缺少 Chunker/Embedding/VectorStore）"}
	}
	if s.processor == nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "异步处理器未初始化"}
	}
	if err := s.validateKBEmbeddingConfig(&article.KnowledgeBase); err != nil {
		return err
	}

	// in-flight 读检查：文章正在处理中时拒绝重复发布（用户主动重发场景足够；
	// scanner 的 CAS 声明提供原子保证）。
	if isProcessActive(article.ProcessStatus) {
		return errcode.AppError{Code: errcode.ErrParam, Message: "文章正在处理中，请稍后重试"}
	}

	id := article.ID
	content := article.Content
	if strings.TrimSpace(content) == "" {
		return errcode.AppError{Code: errcode.ErrParam, Message: "文章内容为空，无法发布"}
	}

	// 元数据补全：解析 frontmatter → 若 type 缺失/非法则 LLM 推断 → 提工单标记人工复核
	meta, body := ParseArticleMeta(content)
	effectiveType := meta.Type
	if effectiveType == "" {
		effectiveType = article.ArticleType // DB 列
	}
	needsCompletion := !IsAllowedType(effectiveType) // type 缺失/非法 → 需 LLM 补全 + 提工单
	if article.KnowledgeBase.OwnerID == nil && article.KnowledgeBase.OrganizationID == nil && needsCompletion && s.metaCompleter != nil {
		completed, err := s.metaCompleter.Complete(ctx, article.Title, body, meta)
		if err == nil {
			meta = completed
			effectiveType = completed.Type
		}
	}
	// 最终兜底：LLM 失败或未注入 → 降级 guide
	if !IsAllowedType(effectiveType) {
		effectiveType = "guide"
	}
	meta.Type = effectiveType
	if article.ArticleType != effectiveType {
		article.ArticleType = effectiveType
	}
	if len(meta.Tags) > 0 && len(article.Tags) == 0 {
		// LLM 补全的 tags 回写 DB（仅当 DB 无 tags 时）
		article.Tags = marshalTags(meta.Tags)
	}

	// 文件准备完成后原子登记发布。存储或配置失败时保留原状态，可重新提交。
	draftFile := articleFile(article.KBID, article.ID, false)
	formatted := RenderArticleFile(meta, article.Title, body)
	rows, err := s.repo.BeginArticlePublish(ctx, article, publisherID, minioBucket+"/"+draftFile, func(tx *gorm.DB) error {
		if s.auditWriter != nil {
			if err := s.auditWriter.WriteWithTx(ctx, tx, publisherID, "knowledge.publish", "knowledge_article", id, ""); err != nil {
				return err
			}
		}
		if s.storage == nil {
			return nil
		}
		draftDir, filename := pathutil.SplitFileKey(draftFile)
		if err := s.storage.UploadFile(ctx, minioBucket, draftDir, filename, strings.NewReader(formatted), int64(len(formatted)), "text/markdown"); err != nil {
			return errcode.AppError{Code: errcode.ErrStorageUnavailable, Message: "上传文章正文失败: " + err.Error()}
		}
		return nil
	}, guard)
	if err != nil {
		var appErr errcode.AppError
		if errors.As(err, &appErr) {
			return appErr
		}
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "更新文章状态失败: " + err.Error()}
	}
	if rows == 0 {
		return errcode.AppError{Code: errcode.ErrConflict, Message: "文章状态已变更，请刷新后重试"}
	}

	// LLM 补全触发时 → 提工单标记人工复核（nil-safe，失败仅记日志）
	if article.KnowledgeBase.OwnerID == nil && article.KnowledgeBase.OrganizationID == nil && needsCompletion && s.ticketCreator != nil {
		articleID := article.ID
		kbID := article.KBID
		resolvedType := effectiveType
		if err := s.ticketCreator.CreateSystemTicket(ctx, request.SystemTicketRequest{
			Title:            fmt.Sprintf("【元数据复核】%s", article.Title),
			Description:      fmt.Sprintf("文章 (ID=%d) 发布时 type 缺失，LLM 推断为 %s。请人工复核分类准确性。", articleID, resolvedType),
			Tags:             []string{"元数据复核", "auto"},
			RelatedArticleID: &articleID,
			RelatedKBID:      &kbID,
			Reason:           "metadata_auto_completed",
		}); err != nil {
			slog.Warn("元数据复核工单创建失败", "article_id", articleID, "error", err)
		}
	}

	article.MinioPath = minioBucket + "/" + draftFile
	article.Status = model.ArticleStatusPublished
	article.ProcessingVersion++
	article.ProcessRetryCount = 0
	submitErr := s.submitArticleProcessing(article, onIndexed)
	if submitErr != nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "提交处理任务失败: " + submitErr.Error()}
	}
	return nil
}

// Reindex 重新处理已发布正文，保持旧分块可查直至替换成功。
func (s *KnowledgeService) Reindex(ctx context.Context, id, actorID int64) error {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return err
	}
	if article.Status != model.ArticleStatusPublished || article.ProcessStatus != "completed" {
		return errcode.AppError{Code: errcode.ErrConflict, Message: "仅已发布且索引完成的文章可在线重建"}
	}
	if s.processor == nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "文档处理器未初始化"}
	}
	claimed, err := s.repo.BeginOnlineReindex(ctx, article, func(tx *gorm.DB) error {
		if s.auditWriter == nil {
			return nil
		}
		return s.auditWriter.WriteWithTx(ctx, tx, actorID, "knowledge.reindex", "knowledge_article", id, "")
	})
	if err != nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "登记重建任务失败: " + err.Error()}
	}
	if !claimed {
		return errcode.AppError{Code: errcode.ErrConflict, Message: "文章状态已变更或缺少可用分块"}
	}
	article.ProcessingVersion++
	article.ProcessRetryCount = 0
	if err := s.submitArticleProcessing(article, nil); err != nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "提交处理任务失败: " + err.Error()}
	}
	return nil
}

// submitArticleProcessing 让发布、在线重建和重试任务共用正文来源与索引收尾。
func (s *KnowledgeService) submitArticleProcessing(article *model.KnowledgeArticle, onIndexed func()) error {
	submitted := time.Now()
	task := rag.ProcessTask{
		ArticleID: article.ID,
		KBID:      article.KBID,
		Content:   formatArticleText(article.Title, article.Content),
		FileType:  "txt",
		AllowsEmbedding: func(ctx context.Context, kbID int64) (bool, error) {
			// 后台队列没有请求身份。私库只建文本索引，不调用外部向量服务。
			if article.KnowledgeBase.OwnerID != nil || article.KnowledgeBase.OrganizationID != nil {
				return false, nil
			}
			return s.AllowsEmbedding(ctx, kbID)
		},
		EmbeddingModel: s.effectiveEmbeddingModel(article.KnowledgeBase.EmbeddingModel),
		Advance: func(ctx context.Context, status string) (bool, error) {
			return s.repo.UpdateProcessing(ctx, article, map[string]any{"process_status": status})
		},
		OnStatusChange: func(_ int64, status, errMsg string) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if status == "completed" {
				metrics.Observe(metrics.IndexingJob, submitted, nil)
				if onIndexed != nil {
					onIndexed()
				}
				s.finishPublishedFile(ctx, article)
				return
			}
			if s.updateProcessStatus(ctx, article, status, errMsg) && status == "failed" {
				metrics.Observe(metrics.IndexingJob, submitted, errors.New(errMsg))
			}
		},
		OnInterrupted: func(_ int64) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// 关闭导致的中断不消耗失败重试次数，当前版本在下次扫描时可领用。
			_, err := s.repo.UpdateProcessing(ctx, article, map[string]any{
				"process_status": "failed", "process_error": "服务关闭，等待恢复索引",
				"next_retry_at": gorm.Expr("now()"),
			})
			if err != nil {
				slog.Warn("安排中断的文档任务恢复失败", "article_id", article.ID, "error", err)
			}
		},
		Finalize: func(ctx context.Context, _ int64, wordCount int, chunks []adapter.VectorChunk) error {
			return s.finalizeArticleVectors(ctx, article, wordCount, chunks)
		},
	}
	if s.storage != nil {
		task.Bucket, task.Key = minioBucket, strings.TrimPrefix(article.MinioPath, minioBucket+"/")
	}
	err := s.processor.Submit(task)
	if !errors.Is(err, rag.ErrProcessQueueFull) {
		return err
	}
	// 尚未开始处理，登记等待时间，重试次数只由实际执行失败增加。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	current, saveErr := s.repo.UpdateProcessing(ctx, article, map[string]any{"next_retry_at": gorm.Expr("now()")})
	if saveErr != nil {
		return fmt.Errorf("登记待入队任务失败: %w", saveErr)
	}
	if !current {
		return errors.New("登记待入队任务时文章状态已变更")
	}
	return nil
}

// Disable 停用文章，保留分块供重新启用，发布状态和索引版本同步提交。
func (s *KnowledgeService) Disable(ctx context.Context, id int64, operatorID int64) error {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return err
	}
	if article.Status != model.ArticleStatusPublished {
		return errcode.AppError{Code: errcode.ErrParam, Message: "仅已发布状态可停用"}
	}
	afterCommit, err := s.disableArticle(ctx, s.repo, article, operatorID)
	if err == nil {
		afterCommit()
	}
	return err
}

// DisableWithdrawn 与来源核验共用事务。调用方仅在外层提交后清理旧文件并通知索引。
func (s *KnowledgeService) DisableWithdrawn(ctx context.Context, tx *gorm.DB, article *model.KnowledgeArticle) (func(), error) {
	return s.disableArticle(ctx, NewKnowledgeRepo(tx), article, 0)
}

func (s *KnowledgeService) disableArticle(ctx context.Context, repo knowledgeRepo, article *model.KnowledgeArticle, operatorID int64) (func(), error) {
	id := article.ID
	publishedFile := articleFile(article.KBID, article.ID, true)
	if key := revisionFile(article); key != "" {
		publishedFile = key
	}
	draftFile := articleFile(article.KBID, article.ID, false)
	copied := false
	if err := repo.UpdateArticleDisable(ctx, article, func(tx *gorm.DB) error {
		if s.auditWriter != nil {
			if err := s.auditWriter.WriteWithTx(ctx, tx, operatorID, "knowledge.disable", "knowledge_article", id, ""); err != nil {
				return err
			}
		}
		// 历史标题路径可能由多篇文章共享，只搬移当前文章的独立文件。
		if article.MinioPath == minioBucket+"/"+publishedFile {
			if err := s.copyArticleFile(ctx, minioBucket, publishedFile, draftFile); err != nil {
				return errcode.AppError{Code: errcode.ErrStorageUnavailable, Message: "停用时保存草稿正文失败"}
			}
			copied = true
			return NewKnowledgeRepo(tx).UpdateArticleMinioPath(ctx, id, minioBucket+"/"+draftFile)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return func() {
		if copied {
			s.cleanupSupersededArticleFile(id, publishedFile, draftFile)
		}
		if s.onKBChanged != nil {
			s.onKBChanged(article.KBID)
		}
	}, nil
}

// Enable 启用已停用文章——重新执行分块→embedding→pgvector 写入并发布。
func (s *KnowledgeService) Enable(ctx context.Context, id int64, publisherID int64) error {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return err
	}
	if article.Status != model.ArticleStatusDisabled {
		return errcode.AppError{Code: errcode.ErrParam, Message: "仅已停用状态的文章可启用"}
	}
	return s.republishFromApproved(ctx, article, publisherID, nil, nil)
}

// DeleteArticle 删除文章（任意状态均可删除，存储清理异步执行）。
func (s *KnowledgeService) DeleteArticle(ctx context.Context, id int64) error {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return err
	}
	if err := s.repo.DeleteArticle(ctx, id); err != nil {
		return err
	}
	go s.cleanupArticleFiles(article)
	if s.onKBChanged != nil {
		s.onKBChanged(article.KBID)
	}
	return nil
}

// =============================================================================
// List / Detail
// =============================================================================

// toArticleResponse 将 model 转为 API 响应结构（复用 ListArticles 和 GetArticleDetail）。
func toArticleResponse(a model.KnowledgeArticle, userNames map[int64]string) response.ArticleResponse {
	return response.ArticleResponse{
		ID: a.ID, KBID: a.KBID, KBName: a.KnowledgeBase.Name,
		Title: a.Title, Content: a.Content, Tags: unmarshalTags(a.Tags),
		Status: a.Status, StatusText: model.ArticleStatusText(a.Status),
		SourceType: a.SourceType, SourceTypeText: model.ArticleSourceTypeText(a.SourceType),
		ArticleType: a.ArticleType,
		FileType:    a.FileType, MinioPath: a.MinioPath,
		WordCount: a.WordCount, ChunkCount: a.ChunkCount,
		ProcessStatus: a.ProcessStatus, ProcessError: a.ProcessError, ServingPreviousIndex: a.ServingPreviousIndex,
		CreatedBy: a.CreatedBy, CreatedByName: userNames[a.CreatedBy],
		ReviewedBy: a.ReviewedBy, PublishedBy: a.PublishedBy,
		PublishedByName: userNames[ptrVal(a.PublishedBy)],
		ReviewComment:   a.ReviewComment,
		CreatedAt:       a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
}

// ListArticles 分页查询文章列表，支持 keyword 搜索（标题/标签模糊匹配）。
func (s *KnowledgeService) ListArticles(ctx context.Context, kbID int64, status int, sourceType int, processStatus string, keyword string, page, pageSize int) (*response.ArticleListResponse, error) {
	articles, total, err := s.repo.ListArticles(ctx, kbID, status, sourceType, processStatus, keyword, page, pageSize)
	if err != nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "查询文章列表失败: " + err.Error()}
	}

	userNames := s.resolveUserNames(ctx, articles)
	result := make([]response.ArticleResponse, len(articles))
	for i, a := range articles {
		result[i] = toArticleResponse(a, userNames)
	}

	return &response.ArticleListResponse{Articles: result, Total: total}, nil
}

// ListPublishedCatalog 返回 Agent 目录页。管理端的文章详情通过独立接口读取。
func (s *KnowledgeService) ListPublishedCatalog(ctx context.Context, kbID int64, filter rag.MetaFilter, limit, offset int) (*response.ArticleListResponse, error) {
	articles, total, err := s.repo.ListPublishedCatalog(ctx, kbID, filter, limit, offset)
	if err != nil {
		return nil, err
	}
	result := make([]response.ArticleResponse, len(articles))
	for i, article := range articles {
		result[i] = toArticleResponse(article, nil)
	}
	return &response.ArticleListResponse{Articles: result, Total: total}, nil
}

// PublishedByTitle 仅在指定库内唯一命中时交付已发布正文。
func (s *KnowledgeService) PublishedByTitle(ctx context.Context, kbID int64, title string) (article *model.KnowledgeArticle, ambiguous bool, err error) {
	rows, err := s.repo.PublishedByTitle(ctx, kbID, title)
	if err != nil || len(rows) != 1 {
		return nil, len(rows) > 1, err
	}
	return &rows[0], false, nil
}

// ReadPublishedBodies 读取 Agent 所需的正文和元数据，摘要长度按 Unicode 字符计算。
func (s *KnowledgeService) ReadPublishedBodies(ctx context.Context, kbID int64, ids []int64, maxChars int) ([]response.ArticleResponse, error) {
	articles, err := s.repo.ReadPublishedBodies(ctx, kbID, ids, maxChars)
	if err != nil {
		return nil, err
	}
	result := make([]response.ArticleResponse, len(articles))
	for i, article := range articles {
		if maxChars > 0 && len(article.Content) > maxChars {
			content := []rune(article.Content)
			if len(content) > maxChars {
				article.Content = string(content[:maxChars]) + "\n..."
			}
		}
		result[i] = toArticleResponse(article, nil)
	}
	return result, nil
}

// GetArticleDetail 获取文章详情（含切片）。
func (s *KnowledgeService) GetArticleDetail(ctx context.Context, id int64) (*response.ArticleDetailResponse, error) {
	article, err := s.findArticle(ctx, id)
	if err != nil {
		return nil, err
	}

	chunks, err := s.repo.FindChunksByArticleID(ctx, id)
	if err != nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "查询切片失败: " + err.Error()}
	}

	userNames := s.resolveUserNames(ctx, []model.KnowledgeArticle{*article})
	chunkResponses := make([]response.ChunkResponse, len(chunks))
	for i, c := range chunks {
		chunkResponses[i] = response.ChunkResponse{
			ID: c.ID, KBID: c.KBID, Content: c.Content, ChunkIndex: c.ChunkIndex,
			EmbeddingModel: c.EmbeddingModel, VectorDimension: c.VectorDimension,
			CreatedAt: c.CreatedAt,
		}
	}

	return &response.ArticleDetailResponse{
		ArticleResponse: toArticleResponse(*article, userNames),
		Chunks:          chunkResponses,
	}, nil
}

// =============================================================================
// 文档上传与处理
// =============================================================================

// UploadDocuments 上传文档到知识库（解析→创建文章，分块/embedding 推迟到 Publish）。
func (s *KnowledgeService) UploadDocuments(ctx context.Context, kbID int64, userID int64, filename string, fileType string, fileSize int64, tags []string, content io.ReaderAt) (*model.KnowledgeArticle, error) {
	kb, err := s.repo.FindKBByID(ctx, kbID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "知识库不存在"}
		}
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "查询知识库失败: " + err.Error()}
	}

	// 解析器会把图片写入共享公开目录，私库在附件分域完成前只接收正文。
	if kb.OwnerID != nil || kb.OrganizationID != nil {
		return nil, errcode.AppError{Code: errcode.ErrParam, Message: "私有知识库暂不支持文件上传，请使用文本正文"}
	}
	if !allowedDocumentTypes[fileType] {
		return nil, errcode.AppError{Code: errcode.ErrParam, Message: "不支持的文件格式: " + fileType + "（支持: pdf/docx/xlsx/pptx/md/txt/jpg/png/gif/bmp/webp）"}
	}

	if fileSize > s.maxUploadSize {
		return nil, errcode.AppError{Code: errcode.ErrParam, Message: fmt.Sprintf("文件大小超过限制（最大 %d MB）", s.maxUploadSize/1024/1024)}
	}

	title := strings.TrimSuffix(filename, "."+fileType)
	if title == "" {
		title = filename
	}

	if err := s.checkTitleUnique(ctx, kbID, title, 0); err != nil {
		return nil, err
	}

	if fileSize <= 0 {
		return nil, errcode.AppError{Code: errcode.ErrParam, Message: "文件内容为空"}
	}

	if s.docParser == nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "文档解析器未初始化"}
	}
	result, err := s.docParser.ParseSizedContext(ctx, content, fileSize, fileType)
	if err != nil {
		return nil, errcode.AppError{Code: errcode.ErrParam, Message: "文档解析失败: " + err.Error()}
	}
	text := result.Markdown
	if strings.TrimSpace(text) == "" {
		return nil, errcode.AppError{Code: errcode.ErrParam, Message: "文档内容为空"}
	}

	tagsJSON := marshalTags(tags)
	article := &model.KnowledgeArticle{
		KBID:       kbID,
		Title:      title,
		Content:    text,
		Tags:       tagsJSON,
		SourceType: 2, // 文档上传
		FileType:   fileType,
		WordCount:  len([]rune(text)),
		Status:     1,
		CreatedBy:  userID,
	}

	if err := s.repo.CreateArticle(ctx, article); err != nil {
		return nil, errcode.AppError{Code: errcode.ErrUnknown, Message: "创建文章失败: " + err.Error()}
	}

	fileKey := articleFile(kbID, article.ID, false)
	article.MinioPath = minioBucket + "/" + fileKey
	if err := s.repo.UpdateArticleMinioPath(ctx, article.ID, article.MinioPath); err != nil {
		slog.Warn("更新文章存储路径失败", "article_id", article.ID, "error", err)
	}
	if err := s.uploadArticleFileSync(ctx, minioBucket, fileKey, formatArticleText(title, text), result.Images); err != nil {
		slog.Warn("写入文档草稿文件失败，正文可从数据库恢复", "article_id", article.ID, "error", err)
	}

	// 文件上传后提工单标记人工复核（解析内容可能残缺，需人工确认）
	if s.ticketCreator != nil {
		articleID := article.ID
		if err := s.ticketCreator.CreateSystemTicket(ctx, request.SystemTicketRequest{
			Title:            fmt.Sprintf("【文档复核】%s", title),
			Description:      fmt.Sprintf("上传文件 %s 已解析为草稿文章 (ID=%d)，请人工复核内容完整性。", filename, articleID),
			Tags:             []string{"文档复核", "auto"},
			RelatedArticleID: &articleID,
			RelatedKBID:      &kbID,
			Reason:           "uploaded_document",
		}); err != nil {
			slog.Warn("文档复核工单创建失败", "article_id", articleID, "error", err)
		}
	}

	return article, nil
}

// GetUploadConfig 返回文档上传配置（大小上限、允许类型、文件数上限）。
func (s *KnowledgeService) GetUploadConfig() response.UploadConfigResponse {
	types := make([]string, 0, len(allowedDocumentTypes))
	for t := range allowedDocumentTypes {
		types = append(types, t)
	}
	sort.Strings(types)
	return response.UploadConfigResponse{
		MaxUploadSizeKB: int(s.maxUploadSize / 1024),
		MaxUploadSize:   s.maxUploadSize,
		AllowedTypes:    types,
		MaxFiles:        maxUploadFileCount,
	}
}

// UploadAsset 上传通用文件（文章内嵌图片/附件等）到 article-assets 目录，返回存储 key 与本地路径。
// 存储路径: {documents 桶}/article-assets/{uuid}{ext}。前端通过 /api/v1/admin/files/article-assets/{filename} 访问。
func (s *KnowledgeService) UploadAsset(ctx context.Context, filename string, contentType string, size int64, reader io.Reader) (string, error) {
	if s.storage == nil {
		return "", errcode.AppError{Code: errcode.ErrUnknown, Message: "存储未初始化"}
	}
	if size > s.maxUploadSize {
		return "", errcode.AppError{Code: errcode.ErrParam, Message: fmt.Sprintf("文件大小超过限制（最大 %d MB）", s.maxUploadSize/1024/1024)}
	}
	ext := filepath.Ext(filename)
	storedName := uuid.NewString() + ext
	if err := s.storage.UploadFile(ctx, minioBucket, articleAssetsDir, storedName, reader, size, contentType); err != nil {
		return "", errcode.AppError{Code: errcode.ErrUnknown, Message: "文件上传失败: " + err.Error()}
	}
	return storedName, nil
}

// openStoredFile 打开应用管理的文件，供 HTTP 接口按需读取。
func (s *KnowledgeService) openStoredFile(ctx context.Context, dir, filename string) (*storage.File, error) {
	if s.storage == nil {
		return nil, errcode.AppError{Code: errcode.ErrStorageUnavailable, Message: "存储未初始化"}
	}
	return s.storage.DownloadFile(ctx, minioBucket, dir, filename)
}

// GetDocumentStatus 查询文档处理状态。
func (s *KnowledgeService) GetDocumentStatus(ctx context.Context, kbID int64, articleID int64) (*response.DocumentStatusResponse, error) {
	article, err := s.findArticle(ctx, articleID)
	if err != nil {
		return nil, err
	}
	if article.KBID != kbID {
		return nil, errcode.AppError{Code: errcode.ErrNotFound, Message: "文章不属于指定知识库"}
	}
	return &response.DocumentStatusResponse{
		ArticleID:     article.ID,
		FileName:      article.Title,
		ProcessStatus: mapArticleToProcessStatus(article),
		ProcessError:  article.ProcessError,
	}, nil
}

// RetryDocument 重试文档处理（仅 process_status=failed 可重试）。
func (s *KnowledgeService) RetryDocument(ctx context.Context, kbID int64, articleID int64) error {
	article, err := s.findArticle(ctx, articleID)
	if err != nil {
		return err
	}
	if article.KBID != kbID {
		return errcode.AppError{Code: errcode.ErrNotFound, Message: "文章不属于指定知识库"}
	}
	if article.Status == model.ArticleStatusDisabled || article.ProcessStatus != "failed" {
		return errcode.AppError{Code: errcode.ErrParam, Message: "仅处理失败的文章可重试"}
	}
	if s.processor == nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "文档处理器未初始化"}
	}

	rows, err := s.repo.ClaimArticleProcessing(ctx, article)
	if err != nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "声明文章处理归属失败: " + err.Error()}
	}
	if rows == 0 {
		return errcode.AppError{Code: errcode.ErrParam, Message: "文章状态已变更，请刷新后重试"}
	}
	article.ProcessingVersion++
	if err := s.submitArticleProcessing(article, nil); err != nil {
		return errcode.AppError{Code: errcode.ErrUnknown, Message: "提交处理任务失败: " + err.Error()}
	}
	return nil
}

// =============================================================================
// 辅助函数
// =============================================================================

// updateProcessStatus 只记录当前任务的状态，失败时在同一次更新中安排重试。
func (s *KnowledgeService) updateProcessStatus(ctx context.Context, article *model.KnowledgeArticle, status, errMsg string) bool {
	fields := map[string]any{"process_status": status}
	if status == "failed" {
		fields["process_error"] = errMsg
		fields["next_retry_at"] = nil
		if article.ProcessRetryCount < s.maxRetries {
			fields["next_retry_at"] = time.Now().Add(s.retryBaseDelay << article.ProcessRetryCount)
			fields["process_retry_count"] = gorm.Expr("process_retry_count + 1")
		}
	}
	current, err := s.repo.UpdateProcessing(ctx, article, fields)
	if err != nil {
		slog.Warn("更新文档处理状态失败", "article_id", article.ID, "status", status, "error", err)
	}
	return current && err == nil
}

// StartRetryScanner 轮询到期失败的文档并重新提交处理。阻塞,应在 goroutine 中调用。
func (s *KnowledgeService) StartRetryScanner(ctx context.Context, interval time.Duration) {
	if s.processor == nil {
		slog.Info("处理器未初始化，重试扫描器不启动")
		return
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.scanAndRetry(ctx)
		}
	}
}

// scanAndRetry 拾取待入队、到期重试和停滞的任务。
func (s *KnowledgeService) scanAndRetry(ctx context.Context) {
	limit := min(10, s.processor.FreeQueueSlots())
	if limit == 0 {
		return
	}
	articles, err := s.repo.ListArticlesForRetry(ctx, limit, time.Now().Add(-stuckProcessingThreshold))
	if err != nil {
		slog.Warn("查询待重试文章失败", "error", err)
		return
	}
	for _, article := range articles {
		// CAS 声明归属：仅首个声明者通过（failed→processing 或 stuck→processing），
		// 其余跳过，避免并发双写导致"索引已写但状态被另一任务覆盖为 failed"。
		rows, err := s.repo.ClaimArticleProcessing(ctx, &article)
		if err != nil {
			slog.Warn("声明文章处理归属失败", "article_id", article.ID, "error", err)
			continue
		}
		if rows == 0 {
			continue // 另一 worker 已声明，跳过
		}
		article.ProcessingVersion++
		if err := s.submitArticleProcessing(&article, nil); err != nil {
			slog.Warn("重试提交处理任务失败", "article_id", article.ID, "error", err)
		}
	}
}

// finalizeArticleVectors 锁住当前任务后，在同一事务提交向量、计数和处理终态。
func (s *KnowledgeService) finalizeArticleVectors(ctx context.Context, article *model.KnowledgeArticle, wordCount int, chunks []adapter.VectorChunk) error {
	applied, err := s.repo.WithIndexJob(ctx, article, activeProcessingStates, func(tx *gorm.DB, current *model.KnowledgeArticle) error {
		if err := s.store.ReplaceVectorsWithTx(ctx, tx, current.ID, chunks); err != nil {
			return err
		}
		return NewKnowledgeRepo(tx).CompleteArticleProcessing(ctx, current.ID, wordCount, len(chunks))
	})
	if err != nil {
		return err
	}
	if !applied {
		return errors.New("索引任务版本已变更")
	}
	return nil
}

// finishPublishedFile 在同一任务仍然已发布且已完成时，整理正文路径。
func (s *KnowledgeService) finishPublishedFile(ctx context.Context, article *model.KnowledgeArticle) {
	if article.Status != model.ArticleStatusPublished {
		return
	}
	draftFile := articleFile(article.KBID, article.ID, false)
	publishedFile := articleFile(article.KBID, article.ID, true)
	copied := false
	applied, err := s.repo.WithIndexJob(ctx, article, []string{"completed"}, func(tx *gorm.DB, current *model.KnowledgeArticle) error {
		if current.MinioPath != minioBucket+"/"+draftFile {
			return nil
		}
		if err := s.copyArticleFile(ctx, minioBucket, draftFile, publishedFile); err != nil {
			return err
		}
		copied = true
		return NewKnowledgeRepo(tx).UpdateArticleMinioPath(ctx, current.ID, minioBucket+"/"+publishedFile)
	})
	if err != nil {
		slog.Warn("更新发布正文路径失败", "article_id", article.ID, "error", err)
	} else if applied && copied {
		s.cleanupSupersededArticleFile(article.ID, draftFile, publishedFile)
	}
	if applied && s.onKBChanged != nil {
		s.onKBChanged(article.KBID)
	}
}

func isProcessActive(processStatus string) bool {
	return slices.Contains(activeProcessingStates, processStatus)
}

// resolveUserNames 批量解析用户名（去重后一次查询，避免 N+1）。
func (s *KnowledgeService) resolveUserNames(ctx context.Context, articles []model.KnowledgeArticle) map[int64]string {
	if s.userNames == nil || len(articles) == 0 {
		return map[int64]string{}
	}
	ids := make(map[int64]bool)
	for _, a := range articles {
		if a.CreatedBy > 0 {
			ids[a.CreatedBy] = true
		}
		if a.PublishedBy != nil && *a.PublishedBy > 0 {
			ids[*a.PublishedBy] = true
		}
	}
	if len(ids) == 0 {
		return map[int64]string{}
	}
	idList := make([]int64, 0, len(ids))
	for id := range ids {
		idList = append(idList, id)
	}
	users, err := s.userNames.FindByIDs(ctx, idList)
	if err != nil {
		slog.Warn("批量查询用户名失败", "error", err)
		return map[int64]string{}
	}
	m := make(map[int64]string, len(users))
	for _, u := range users {
		m[u.ID] = u.RealName
	}
	return m
}

func ptrVal(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// maxTagCount 标签数量上限，防止 JSONB 膨胀。
const maxTagCount = 10

func marshalTags(tags []string) datatypes.JSON {
	if len(tags) == 0 {
		return datatypes.JSON(`[]`)
	}
	seen := make(map[string]bool, len(tags))
	clean := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		clean = append(clean, t)
		if len(clean) >= maxTagCount {
			break
		}
	}
	if len(clean) == 0 {
		return datatypes.JSON(`[]`)
	}
	data, _ := json.Marshal(clean)
	return datatypes.JSON(data)
}

func unmarshalTags(data datatypes.JSON) []string {
	if len(data) == 0 {
		return []string{}
	}
	var tags []string
	_ = json.Unmarshal(data, &tags)
	if tags == nil {
		return []string{}
	}
	return tags
}

// mapArticleToProcessStatus 返回文章处理状态（取值见 rag.Processor）。
func mapArticleToProcessStatus(article *model.KnowledgeArticle) string {
	if article.ProcessStatus != "" {
		return article.ProcessStatus
	}
	return "pending"
}

// cleanupArticleFiles 异步清理文章的 .md 文件（草稿与已发布两态各一份，幂等）。
// 图片在全局 image/ 目录、跨文章共享，不在此清理（定时任务仅核查引用）。
func (s *KnowledgeService) cleanupArticleFiles(article *model.KnowledgeArticle) {
	if s.storage == nil {
		return
	}
	bg := context.Background()
	if key := revisionFile(article); key != "" {
		dir, filename := pathutil.SplitFileKey(key)
		deleteArticleFile(bg, s.storage, dir, filename)
	}
	for _, published := range []bool{false, true} {
		dir, filename := pathutil.SplitFileKey(articleFile(article.KBID, article.ID, published))
		deleteArticleFile(bg, s.storage, dir, filename)
	}
}

// uploadArticleFileSync 同步写入正文，避免响应后的旧版本覆盖后续编辑或发布。
func (s *KnowledgeService) uploadArticleFileSync(ctx context.Context, bucket, fileKey, content string, images map[string][]byte) error {
	if s.storage == nil {
		return nil
	}
	dir, filename := pathutil.SplitFileKey(fileKey)
	if err := s.storage.UploadFile(ctx, bucket, dir, filename, strings.NewReader(content), int64(len(content)), "text/markdown"); err != nil {
		return fmt.Errorf("同步上传文章失败: %w", err)
	}
	for name, data := range images {
		if err := s.storage.UploadFile(ctx, bucket, imageDir, name, bytes.NewReader(data), int64(len(data)), imageContentType(name)); err != nil {
			slog.Warn("同步上传图片失败", "bucket", bucket, "name", name, "error", err)
		}
	}
	return nil
}

// copyArticleFile 为路径切换准备正文，源文件保留到数据库提交之后。
func (s *KnowledgeService) copyArticleFile(ctx context.Context, bucket, srcKey, dstKey string) error {
	if s.storage == nil {
		return nil
	}
	srcDir, srcName := pathutil.SplitFileKey(srcKey)
	reader, err := s.storage.DownloadFile(ctx, bucket, srcDir, srcName)
	if err != nil {
		return fmt.Errorf("下载源正文 %s 失败: %w", srcKey, err)
	}
	data, rErr := io.ReadAll(reader)
	reader.Close()
	if rErr != nil {
		return fmt.Errorf("读取源正文 %s 失败: %w", srcKey, rErr)
	}
	dstDir, dstName := pathutil.SplitFileKey(dstKey)
	if err := s.storage.UploadFile(ctx, bucket, dstDir, dstName, bytes.NewReader(data), int64(len(data)), "text/markdown"); err != nil {
		return fmt.Errorf("复制正文至 %s 失败: %w", dstKey, err)
	}
	return nil
}

// cleanupSupersededArticleFile 确认新路径仍在使用后清理旧文件，防止与下一次切换交错。
func (s *KnowledgeService) cleanupSupersededArticleFile(articleID int64, oldKey, newKey string) {
	if s.storage == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir, filename := pathutil.SplitFileKey(oldKey)
	if err := s.repo.WithArticleFilePath(ctx, articleID, minioBucket+"/"+newKey, func() error {
		return s.storage.DeleteFile(ctx, minioBucket, dir, filename)
	}); err != nil {
		slog.Warn("清理已切换的文章正文失败", "article_id", articleID, "key", oldKey, "error", err)
	}
}

// deleteArticleFile 删除单个文章 .md 文件（幂等，文件不存在不报错）。
func deleteArticleFile(ctx context.Context, sc storage.StorageClient, dir, filename string) {
	if sc == nil || dir == "" || filename == "" {
		return
	}
	if err := sc.DeleteFile(ctx, minioBucket, dir, filename); err != nil {
		slog.Warn("删除文章文件失败", "dir", dir, "filename", filename, "error", err)
	}
}

// imageContentType 根据文件扩展名推断 HTTP Content-Type。
func imageContentType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	case ".webp":
		return "image/webp"
	case ".tiff", ".tif":
		return "image/tiff"
	default:
		return "application/octet-stream"
	}
}

func (s *KnowledgeService) CheckLibrary(ctx context.Context, id int64) error {
	_, err := s.repo.FindKBByID(ctx, id)
	return err
}
