package model

import (
	"time"

	"gorm.io/datatypes"
)

// RevisionFileCleanup 不级联删除，文章删除后仍需回收未提交的版本文件。
type RevisionFileCleanup struct {
	Path      string    `gorm:"primaryKey;size:512"`
	ArticleID int64     `gorm:"not null"`
	KBID      int64     `gorm:"not null"`
	ReadyAt   time.Time `gorm:"not null;index"`
}

// ArticleRevision 存档自动切换前的正文与证据，随文章删除。
type ArticleRevision struct {
	ArticleID int64            `gorm:"primaryKey;autoIncrement:false"`
	Version   int64            `gorm:"primaryKey;autoIncrement:false"`
	Article   KnowledgeArticle `gorm:"foreignKey:ArticleID;constraint:OnDelete:CASCADE" json:"-"`
	Content   string           `gorm:"type:text;not null"`
	Evidence  datatypes.JSON   `gorm:"type:jsonb;not null" json:"-"`
	CreatedAt time.Time
}

// KnowledgeBase 知识库表
type KnowledgeBase struct {
	OrganizationID   *int64    `gorm:"index;<-:create" json:"-"`       // 组织成员由指定的用户组角色维护
	PersonalKey      *int64    `gorm:"uniqueIndex;<-:create" json:"-"` // 每个账号幂等开通一个个人库
	OwnerID          *int64    `gorm:"index;<-:create" json:"-"`       // 与组织均为空时共享，归属仅创建时指定
	ID               int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	Name             string    `gorm:"type:varchar(128);not null" json:"name"`
	Description      string    `gorm:"type:text" json:"description"`
	RAGWorkspaceSlug string    `gorm:"type:varchar(128);uniqueIndex;column:rag_workspace_slug" json:"rag_workspace_slug"`
	TextOnly         bool      `gorm:"not null;default:false" json:"text_only"`
	EmbeddingModel   string    `gorm:"type:varchar(128);not null;column:embedding_model" json:"embedding_model"`
	VectorDimension  int       `gorm:"not null;column:vector_dimension" json:"vector_dimension"`
	CreatedBy        int64     `gorm:"column:created_by" json:"created_by"`
	CreatedAt        time.Time `gorm:"not null" json:"created_at"`
	UpdatedAt        time.Time `gorm:"not null" json:"updated_at"`
}

func (KnowledgeBase) TableName() string { return "knowledge_bases" }

// KnowledgeArticle 知识文章表（统一文章模型：title + content + source_type）。
type KnowledgeArticle struct {
	ID                   int64          `gorm:"primaryKey;autoIncrement" json:"id"`
	KBID                 int64          `gorm:"not null;column:kb_id" json:"kb_id"`
	KnowledgeBase        KnowledgeBase  `gorm:"foreignKey:KBID;references:ID" json:"knowledge_base,omitempty"`
	Title                string         `gorm:"type:varchar(255);not null;column:title" json:"title"`
	Content              string         `gorm:"type:text;not null;column:content" json:"content"`
	Tags                 datatypes.JSON `gorm:"type:jsonb" json:"tags"`
	Status               int16          `gorm:"not null;default:1;index:idx_articles_status" json:"status"`
	SourceType           int16          `gorm:"not null;default:1;column:source_type" json:"source_type"`
	ArticleType          string         `gorm:"type:varchar(32);column:article_type" json:"article_type"` // 空=未分类，发布时 LLM 补全
	WordCount            int            `gorm:"not null;default:0;column:word_count" json:"word_count"`
	ChunkCount           int            `gorm:"not null;default:0;column:chunk_count" json:"chunk_count"`
	FileType             string         `gorm:"type:varchar(16);column:file_type" json:"file_type"`
	MinioPath            string         `gorm:"type:varchar(512);column:minio_path;index" json:"minio_path"`
	ProcessStatus        string         `gorm:"type:varchar(16);not null;default:pending;column:process_status;index:idx_articles_process_status" json:"process_status"`
	ProcessingVersion    int64          `gorm:"not null;default:0" json:"-"`                          // 每次认领索引任务递增
	ServingPreviousIndex bool           `gorm:"not null;default:false" json:"serving_previous_index"` // 重建成功前继续召回旧索引
	ProcessError         string         `gorm:"type:text;column:process_error" json:"process_error"`
	ProcessRetryCount    int            `gorm:"not null;default:0;column:process_retry_count" json:"process_retry_count"`
	NextRetryAt          *time.Time     `gorm:"column:next_retry_at;index:idx_articles_next_retry" json:"next_retry,omitempty"`
	CreatedBy            int64          `gorm:"column:created_by" json:"created_by"`
	ReviewedBy           *int64         `gorm:"column:reviewed_by" json:"reviewed_by"`
	PublishedBy          *int64         `gorm:"column:published_by" json:"published_by"`
	ReviewComment        string         `gorm:"type:text;column:review_comment" json:"review_comment"`
	CreatedAt            time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt            time.Time      `gorm:"not null" json:"updated_at"`
}

func (KnowledgeArticle) TableName() string { return "knowledge_articles" }

// AgentDraftReceipt 保存自动化写入的幂等凭证，文章删除后继续保留凭证。
type AgentDraftReceipt struct {
	OperationID string    `gorm:"type:char(64);primaryKey"`
	TurnID      string    `gorm:"type:uuid;not null;index"`
	ArticleID   int64     `gorm:"not null"`
	CreatedBy   int64     `gorm:"not null"`
	CreatedAt   time.Time `gorm:"not null"`
}

// FullArticleBodySQL 在检索的同一快照中核对分块 kc 与已发布文章 ka。
// 仅比较单块文章，标题、正文或上下文前缀存在差异时按片段处理。
const FullArticleBodySQL = "CASE WHEN ka.chunk_count = 1 AND kc.chunk_index = 0 THEN kc.content = ('# ' || ka.title || '\n\n' || ka.content) ELSE FALSE END"

// KnowledgeChunk 知识切片表
type KnowledgeChunk struct {
	ID              int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	ArticleID       int64     `gorm:"not null;column:article_id;index:idx_chunks_article_id" json:"article_id"`
	KBID            int64     `gorm:"not null;default:0;column:kb_id;index:idx_chunks_kb_id" json:"kb_id"`
	Content         string    `gorm:"type:text;not null" json:"content"`
	ChunkIndex      int       `gorm:"not null;default:0;column:chunk_index" json:"chunk_index"`
	EmbeddingModel  string    `gorm:"type:varchar(128);not null;column:embedding_model" json:"embedding_model"`
	VectorDimension int       `gorm:"not null;column:vector_dimension" json:"vector_dimension"`
	ChunkHash       string    `gorm:"type:varchar(64);column:chunk_hash" json:"chunk_hash"` // SHA256，与正文增量比对
	CreatedAt       time.Time `gorm:"not null" json:"created_at"`
	// embedding halfvec — 由 VectorStore 适配器通过 SQL 直接管理，不走 GORM
}

func (KnowledgeChunk) TableName() string { return "knowledge_chunks" }

// PrivateAsset 受限附件不进入公开静态文件目录。
type PrivateAsset struct {
	ID        string        `gorm:"primaryKey;size:36" json:"id"`
	KBID      int64         `gorm:"index;not null" json:"-"`
	Library   KnowledgeBase `gorm:"foreignKey:KBID;constraint:OnDelete:CASCADE" json:"-"`
	Name      string        `json:"name"`
	Data      []byte        `json:"-"`
	CreatedAt time.Time     `json:"created_at"`
}

// VaultLink 仅记录两端最后一次一致的正文哈希。删除或冲突时保留映射。
type VaultLink struct {
	Version   int64  `gorm:"not null"`
	KBID      int64  `gorm:"primaryKey;autoIncrement:false"`
	Path      string `gorm:"primaryKey;size:512"`
	ArticleID int64  `gorm:"uniqueIndex;not null"`
	Hash      string `gorm:"size:64;not null"`
}
