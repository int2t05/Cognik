// Package agent 提供自建 ReAct 循环与工具接口。
//
// context.go：Agent 上下文 key 定义——会话 ID 等通过 ctx 在调用方 → Loop → 工具间传播。
// MemoryTool 通过 ctx 读取 sessionID，写入 sessions/{id}/，SessionExtractor 读同目录，端到端打通。
package agent

import (
	"context"
	"crypto/sha256"
	"fmt"

	"cognik/internal/shared/pkg/identity"
)

// ctxKey context key 类型（避免与标准库或其他包的 string key 冲突）。
type ctxKey string

const (
	// CtxKeySessionID 会话 ID（调用方注入，memory 工具读取用于 session 记忆隔离）。
	CtxKeySessionID      ctxKey = "session_id"
	ctxKeyTurnID         ctxKey = "turn_id"
	ctxKeyToolInvocation ctxKey = "tool_invocation"
)

// SessionIDFromCtx 从 ctx 提取会话 ID，无则返回空串。
func SessionIDFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(CtxKeySessionID).(string); ok {
		return v
	}
	return ""
}

// WithToolInvocation 为轮次中的一次工具调用分配稳定标识。子 Agent 继承父调用路径。
func WithToolInvocation(ctx context.Context, step, index int) context.Context {
	turnID := TurnIDFromCtx(ctx)
	if turnID == "" {
		return ctx
	}
	id := sha256.Sum256(fmt.Appendf(nil, "%s:%s:%d:%d", turnID, ToolInvocationID(ctx), step, index))
	return context.WithValue(ctx, ctxKeyToolInvocation, fmt.Sprintf("%x", id))
}

// ToolInvocationID 返回内部生成的工具调用标识。
func ToolInvocationID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKeyToolInvocation).(string)
	return id
}

// WithRestoredInvocation 将已验证的持久化父调用标识恢复到子循环。
func WithRestoredInvocation(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKeyToolInvocation, id)
}

// WithTurnID 传递持久化的回复轮次标识，供写入凭证区分不同轮次。
func WithTurnID(ctx context.Context, turnID string) context.Context {
	return context.WithValue(ctx, ctxKeyTurnID, turnID)
}

// TurnIDFromCtx 返回当前轮次的持久化标识。
func TurnIDFromCtx(ctx context.Context) string {
	turnID, _ := ctx.Value(ctxKeyTurnID).(string)
	return turnID
}

// WithSessionID 返回注入了 sessionID 的 ctx。
func WithSessionID(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, CtxKeySessionID, sessionID)
}

// WithUserID 将认证用户传给会话工具和后台任务。
func WithUserID(ctx context.Context, userID int64) context.Context {
	return identity.WithUserID(ctx, userID)
}

// UserIDFromCtx 返回已认证的账户 ID。
func UserIDFromCtx(ctx context.Context) int64 {
	return identity.UserID(ctx)
}

type libraryCheckKey struct{}

// WithLibraryCheck 让主循环与子任务在每个步骤开始时复核当前成员关系。
func WithLibraryCheck(ctx context.Context, check func(context.Context, int64) error) context.Context {
	if check == nil {
		return ctx
	}
	return context.WithValue(ctx, libraryCheckKey{}, check)
}
func checkLibrary(ctx context.Context) error {
	if id, _ := identity.Library(ctx); id > 0 {
		check, ok := ctx.Value(libraryCheckKey{}).(func(context.Context, int64) error)
		if !ok {
			return fmt.Errorf("缺少知识库授权")
		}
		return check(ctx, id)
	}
	return nil
}
