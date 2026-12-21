// Package config 处理在线配置与变更审计。
package config

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"cognik/internal/domain/system/audit"
	"cognik/internal/infra/config"
	"cognik/internal/shared/pkg/errcode"
	resp "cognik/internal/shared/pkg/response"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// LLMInfo 从 .env 派生的 LLM/Embedding 配置(只读,不含 API key)。
type LLMInfo struct {
	LLMBaseURL         string `json:"llm_base_url"`
	LLMModel           string `json:"llm_model"`
	EmbeddingBaseURL   string `json:"embedding_base_url"`
	EmbeddingModel     string `json:"embedding_model"`
	EmbeddingDimension int    `json:"embedding_dimension"`
}

// ConfigHandler 系统配置管理接口（.env 驱动）。
type ConfigHandler struct {
	mu       sync.RWMutex
	cfg      *config.AppConfig
	db       *gorm.DB
	audit    audit.AuditWriter
	turbo    *TurboMode
	onReload func(*config.AppConfig) // 配置变更后重建 LLM/Embedding 客户端（由 main 注入）
}

// NewConfigHandler 注入配置、审计服务和客户端热更新函数。
func NewConfigHandler(cfg *config.AppConfig, db *gorm.DB, writer audit.AuditWriter, onReload func(*config.AppConfig), turbo *TurboMode) *ConfigHandler {
	return &ConfigHandler{cfg: cfg, db: db, audit: writer, onReload: onReload, turbo: turbo}
}

// WatchRuntimeEnv 周期读取共享配置，并在服务关闭时退出。
func (h *ConfigHandler) WatchRuntimeEnv(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var previousError string
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.mu.Lock()
			next, err := config.ReadRuntimeEnv(h.cfg)
			if err == nil {
				h.applyConfig(next)
			}
			h.mu.Unlock()
			if err == nil {
				previousError = ""
			} else if err.Error() != previousError {
				previousError = err.Error()
				slog.Warn("同步在线配置失败", "error", err)
			}
		}
	}
}

// applyConfig 持有配置锁时更新运行客户端和管理页视图。
func (h *ConfigHandler) applyConfig(next *config.AppConfig) {
	if h.onReload != nil && (h.cfg.LLM != next.LLM || h.cfg.Embedding != next.Embedding) {
		h.onReload(next)
	}
	h.cfg = next
}

// GetPublic 获取公开配置值（无需认证,仅 app_name）。
//
// GET /api/v1/public/configs/:key
func (h *ConfigHandler) GetPublic(c *gin.Context) {
	key := c.Param("key")
	if key != "app_name" {
		resp.Error(c, errcode.ErrNotFound, "配置项不存在")
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	resp.Success(c, h.cfg.AppName)
}

// GetLLMInfo 返回 .env 派生的 LLM/Embedding 配置(只读,不含 API key)。
//
// GET /api/v1/admin/configs/llm-info
func (h *ConfigHandler) GetLLMInfo(c *gin.Context) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	resp.Success(c, LLMInfo{
		LLMBaseURL:         h.cfg.LLM.BaseURL,
		LLMModel:           h.cfg.LLM.Model,
		EmbeddingBaseURL:   h.cfg.EmbeddingEndpoint(),
		EmbeddingModel:     h.cfg.Embedding.Model,
		EmbeddingDimension: h.cfg.Embedding.Dimension,
	})
}

// GetEnvConfigs 返回 .env 派生的全部配置项(API key 脱敏)。
//
// GET /api/v1/admin/configs/env
func (h *ConfigHandler) GetEnvConfigs(c *gin.Context) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	resp.Success(c, config.GetEnvConfigs(h.cfg))
}

// UpdateEnvConfig 更新 .env 配置项并触发热重建。
// body: {"key": "COGNIK_LLM_MODEL", "value": "qwen3-4b"}
//
// PUT /api/v1/admin/configs/env
func (h *ConfigHandler) UpdateEnvConfig(c *gin.Context) {
	var body struct {
		Key   string  `json:"key" binding:"required"`
		Value *string `json:"value" binding:"required"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		resp.Error(c, errcode.ErrParam, "请提供配置项和值")
		return
	}
	operatorID := c.GetInt64("userID")
	if operatorID <= 0 {
		resp.Error(c, errcode.ErrAuth, "未登录")
		return
	}
	if h.audit == nil {
		resp.Error(c, errcode.ErrUnknown, "配置变更审计暂不可用")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	newCfg, persist, err := config.PrepareEnvChange(h.cfg, body.Key, *body.Value)
	if err != nil {
		resp.Error(c, errcode.ErrParam, err.Error())
		return
	}

	operationID, err := uuid.NewRandom()
	if err != nil {
		resp.Error(c, errcode.ErrUnknown, "创建配置变更记录失败")
		return
	}
	// 审计详情只包含通过白名单验证的键和服务端生成的关联标识。
	detail, _ := json.Marshal(map[string]string{"key": body.Key, "operation_id": operationID.String()})
	ctx := c.Request.Context()
	if err := h.audit.Write(ctx, operatorID, "config.update.requested", "config", 0, string(detail)); err != nil {
		slog.Error("记录配置变更请求失败", "operation_id", operationID, "operator_id", operatorID, "key", body.Key, "error", err)
		resp.Error(c, errcode.ErrUnknown, "配置变更审计暂不可用")
		return
	}

	// 意图写入后独立记录结果，即使客户端已经取消请求。
	recordOutcome := func(action string) {
		auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := h.audit.Write(auditCtx, operatorID, action, "config", 0, string(detail)); err != nil {
			slog.Error("记录配置变更结果失败", "action", action, "operation_id", operationID, "operator_id", operatorID, "key", body.Key, "error", err)
		}
	}
	if err := ctx.Err(); err != nil {
		recordOutcome("config.update.failed")
		return
	}
	// 共享文件采用读取、修改、替换，跨进程写入需要串行。
	persisted := false
	err = h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext('cognik.runtime_env'))").Error; err != nil {
			return err
		}
		if err := persist(); err != nil {
			return err
		}
		persisted = true
		return nil
	})
	if !persisted {
		slog.Error("配置文件保存失败", "operation_id", operationID, "key", body.Key, "error", err)
		recordOutcome("config.update.failed")
		resp.Error(c, errcode.ErrUnknown, "配置文件保存失败")
		return
	}
	if err != nil {
		slog.Warn("配置文件已保存，释放配置事务时失败", "operation_id", operationID, "key", body.Key, "error", err)
	}
	// 读取其他实例已保存的字段，否则当前实例会用旧快照重建客户端。
	if shared, err := config.ReadRuntimeEnv(newCfg); err == nil {
		newCfg = shared
	} else {
		slog.Warn("配置已保存，但同步其余在线字段失败", "operation_id", operationID, "error", err)
	}
	h.applyConfig(newCfg)
	recordOutcome("config.update.applied")
	resp.Success(c, nil)
}
