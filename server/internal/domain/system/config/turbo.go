// Package config 管理跨实例的 Turbo 模式开关。
package config

import (
	"context"
	"fmt"
	"log/slog"

	"cognik/internal/domain/system/audit"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"
	resp "cognik/internal/shared/pkg/response"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const turboSettingID = 1

type turboModeResponse struct {
	Enabled bool `json:"enabled"`
}

// TurboMode 提供管理端和自动化任务共用的开关。
type TurboMode struct {
	db    *gorm.DB
	audit audit.AuditWriter
}

func NewTurboMode(db *gorm.DB, writer audit.AuditWriter) *TurboMode {
	return &TurboMode{db: db, audit: writer}
}

// Enabled 从共享数据库读取开关，空库默认关闭。
func (m *TurboMode) Enabled(ctx context.Context) (bool, error) {
	var enabled bool
	err := m.db.WithContext(ctx).Raw("SELECT EXISTS (SELECT 1 FROM turbo_settings WHERE id = ? AND enabled)", turboSettingID).Scan(&enabled).Error
	return enabled, err
}

// LockEnabled 在工作提交事务中确认开关，并与管理员关闭操作排序。
func (m *TurboMode) LockEnabled(tx *gorm.DB) (bool, error) {
	var settings []model.TurboSetting
	err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("id = ?", turboSettingID).Limit(1).Find(&settings).Error
	return len(settings) > 0 && settings[0].Enabled, err
}

// Set 将开关与审计同事务提交，重复保存同一状态不新增审计。
func (m *TurboMode) Set(ctx context.Context, operatorID int64, enabled bool) error {
	return m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		change := tx.Exec(
			"INSERT INTO turbo_settings (id, enabled) VALUES (?, ?) ON CONFLICT (id) DO UPDATE "+
				"SET enabled = excluded.enabled WHERE turbo_settings.enabled IS DISTINCT FROM excluded.enabled",
			turboSettingID, enabled,
		)
		if change.Error != nil || change.RowsAffected == 0 {
			return change.Error
		}
		if m.audit == nil {
			return fmt.Errorf("Turbo 审计服务未配置")
		}
		return m.audit.WriteWithTx(ctx, tx, operatorID, "config.turbo.update", "config", 0, fmt.Sprintf(`{"enabled":%t}`, enabled))
	})
}

// GetTurbo 返回当前共享开关。
func (h *ConfigHandler) GetTurbo(c *gin.Context) {
	enabled, err := h.turbo.Enabled(c.Request.Context())
	if err != nil {
		slog.Error("读取 Turbo 模式失败", "error", err)
		resp.Error(c, errcode.ErrUnknown, "读取 Turbo 模式失败")
		return
	}
	resp.Success(c, turboModeResponse{Enabled: enabled})
}

// UpdateTurbo 保存管理员设置，并返回已提交的值。
func (h *ConfigHandler) UpdateTurbo(c *gin.Context) {
	var body struct {
		Enabled *bool `json:"enabled" binding:"required"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		resp.Error(c, errcode.ErrParam, "请提供 Turbo 模式开关值")
		return
	}
	operatorID := c.GetInt64("userID")
	if operatorID <= 0 {
		resp.Error(c, errcode.ErrAuth, "未登录")
		return
	}
	if err := h.turbo.Set(c.Request.Context(), operatorID, *body.Enabled); err != nil {
		slog.Error("保存 Turbo 模式失败", "operator_id", operatorID, "error", err)
		resp.Error(c, errcode.ErrUnknown, "保存 Turbo 模式失败")
		return
	}
	resp.Success(c, turboModeResponse{Enabled: *body.Enabled})
}
