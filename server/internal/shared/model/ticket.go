package model

import (
	"time"

	"gorm.io/datatypes"
)

// Ticket 工单表
type Ticket struct {
	ID                      int64          `gorm:"primaryKey;autoIncrement" json:"id"`
	TicketNo                string         `gorm:"type:varchar(32);uniqueIndex;not null;column:ticket_no" json:"ticket_no"`
	UserID                  int64          `gorm:"not null;column:user_id;index:idx_tickets_user_id" json:"user_id"`
	User                    User           `gorm:"foreignKey:UserID" json:"user,omitempty"`
	Title                   string         `gorm:"type:varchar(255);not null" json:"title"`
	Description             string         `gorm:"type:text;not null" json:"description"`
	Tags                    datatypes.JSON `gorm:"type:jsonb" json:"tags"` // JSON 字符串数组，如 ["网络","VPN"]
	ContactPhone            string         `gorm:"type:varchar(20);not null;column:contact_phone" json:"contact_phone"`
	ContactEmail            string         `gorm:"type:varchar(128);column:contact_email" json:"contact_email"`
	Status                  int16          `gorm:"not null;default:1;index:idx_tickets_status" json:"status"`
	SupplementCount         int16          `gorm:"not null;default:0;column:supplement_count" json:"supplement_count"`
	ChatContext             datatypes.JSON `gorm:"type:jsonb;column:chat_context" json:"chat_context"`
	Source                  int16          `gorm:"not null;default:1" json:"source"`
	DeadlineAt              *time.Time     `gorm:"column:deadline_at" json:"deadline_at"`                                                           // 处理时限，可空
	OverdueNotifiedDeadline *time.Time     `json:"-"`                                                                                               // 最近一次已发送提醒的处理时限
	RelatedArticleID        *int64         `gorm:"column:related_article_id;index:idx_tickets_related_article" json:"related_article_id,omitempty"` // 知识库复核工单关联文章，可空
	RelatedKBID             *int64         `gorm:"column:related_kb_id;index:idx_tickets_related_kb" json:"related_kb_id,omitempty"`                // 知识库复核工单关联 KB，可空
	TicketRecords           []TicketRecord `gorm:"foreignKey:TicketID" json:"ticket_records,omitempty"`
	CreatedAt               time.Time      `gorm:"not null;index:idx_tickets_created_at" json:"created_at"`
	TurboClaim              string         `gorm:"not null;default:''" json:"-"`
	TurboReadyAt            *time.Time     `json:"-"`
	TurboAttempts           int            `gorm:"not null;default:0" json:"-"`
	TurboEvidence           datatypes.JSON `gorm:"type:jsonb" json:"-"`
	TurboReview             string         `gorm:"not null;default:''" json:"-"`
	TurboReviewAttempts     int            `gorm:"not null;default:0" json:"-"`
	TurboArticleVersion     int64          `gorm:"not null;default:0" json:"-"`
	TurboSourceState        string         `gorm:"not null;default:''" json:"-"`
	TurboSourceChecks       datatypes.JSON `gorm:"type:jsonb" json:"-"`
	TurboRevision           datatypes.JSON `gorm:"type:jsonb" json:"-"`
	TurboRevisionResult     string         `gorm:"not null;default:''" json:"-"`
	TurboRevisionAt         *time.Time     `json:"-"`
	TurboSourceCheckedAt    *time.Time     `json:"-"`
	UpdatedAt               time.Time      `gorm:"not null" json:"updated_at"`
}

func (Ticket) TableName() string { return "tickets" }

// TicketRecord 工单处理记录表
type TicketRecord struct {
	ID         int64          `gorm:"primaryKey;autoIncrement" json:"id"`
	TicketID   int64          `gorm:"not null;column:ticket_id;index:idx_ticket_records_ticket_id" json:"ticket_id"`
	OperatorID int64          `gorm:"not null;column:operator_id" json:"operator_id"` // 0=系统自动操作
	Action     string         `gorm:"type:varchar(32);not null" json:"action"`
	Content    string         `gorm:"type:text" json:"content"`
	Detail     datatypes.JSON `gorm:"type:jsonb" json:"detail"`
	CreatedAt  time.Time      `gorm:"not null" json:"created_at"`
}

func (TicketRecord) TableName() string { return "ticket_records" }
