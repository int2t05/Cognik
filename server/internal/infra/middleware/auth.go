// Package middleware 提供 Gin 中间件（JWT 认证、RBAC、CORS、请求日志、RequestID）。
package middleware

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"
	"cognik/internal/shared/pkg/identity"
	"cognik/internal/shared/pkg/jwt"
	"cognik/internal/shared/pkg/response"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// AccessReader 提供账号状态与当前权限的数据库快照。
type AccessReader interface {
	GetAccess(context.Context, int64, string) (int16, []string, error)
}

// JWTAuth 返回 JWT 认证中间件。
func JWTAuth(access AccessReader, secret string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if secret == "" {
			abortWithError(c, errcode.ErrUnknown, "JWT 密钥未配置")
			return
		}

		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			abortWithError(c, errcode.ErrAuth, "缺失 Authorization 头")
			return
		}

		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || parts[0] != "Bearer" {
			abortWithError(c, errcode.ErrAuth, "Authorization 格式错误，应为 Bearer <token>")
			return
		}

		claims, err := jwt.ParseToken(parts[1], secret)
		if err != nil {
			abortWithError(c, errcode.ErrAuth, "令牌无效或已过期")
			return
		}

		if claims.TokenType != "access" {
			abortWithError(c, errcode.ErrAuth, "令牌类型错误，请使用访问令牌")
			return
		}

		if access == nil {
			abortWithError(c, errcode.ErrUnknown, "账号服务暂不可用")
			return
		}
		status, permissions, err := access.GetAccess(c.Request.Context(), claims.UserID, claims.SessionID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			abortWithError(c, errcode.ErrAuth, "登录会话已失效")
			return
		}
		if err != nil {
			slog.Error("读取账号访问状态失败", "user_id", claims.UserID, "error", err)
			abortWithError(c, errcode.ErrUnknown, "账号服务暂不可用")
			return
		}
		if status != model.StatusActive {
			abortWithError(c, errcode.ErrAuth, "账号不可用")
			return
		}
		c.Set("permissions", permissions)
		c.Set("userID", claims.UserID)
		c.Request = c.Request.WithContext(identity.WithUserID(c.Request.Context(), claims.UserID))
		c.Set("authSessionID", claims.SessionID)

		c.Next()
	}
}

// abortWithError 中断请求并返回统一错误响应。
func abortWithError(c *gin.Context, code int, msg string) {
	response.Error(c, code, msg)
	c.Abort()
}
