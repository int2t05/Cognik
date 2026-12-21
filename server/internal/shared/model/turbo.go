// Package model 定义数据库持久化模型。
package model

import "time"

// TurboSetting 保存所有服务实例共用的 Turbo 开关。
type TurboSetting struct {
	ID      int16 `gorm:"primaryKey;autoIncrement:false"`
	Enabled bool  `gorm:"not null"`
}

// TurboGap 是待评估的检索缺口。原检索词仅在后台队列中使用。
type TurboGap struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	Key       string    `gorm:"type:char(64);not null;uniqueIndex"`
	TurnKey   *string   `gorm:"type:char(64);uniqueIndex"` // 同轮同库的改写查询共用凭证
	KBID      int64     `gorm:"not null"`
	UserID    int64     `gorm:"not null"`
	Query     string    `gorm:"not null"`
	Status    string    `gorm:"not null;index:idx_turbo_gap_ready,priority:1"`
	ReadyAt   time.Time `gorm:"not null;index:idx_turbo_gap_ready,priority:2"`
	Claim     string    `gorm:"not null;default:''"`
	Attempts  int       `gorm:"not null;default:0"`
	TicketID  *int64
	CreatedAt time.Time
}
