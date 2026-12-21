// Package agent 定义工具执行的审计边界。
package agent

import (
	"context"
	"errors"
)

// ToolAuditStatus 描述一次工具调用的状态，禁止记录模型输入和工具结果正文。
type ToolAuditStatus string

const (
	ToolAuditSucceeded ToolAuditStatus = "succeeded"
	ToolAuditFailed    ToolAuditStatus = "failed"
	ToolAuditRejected  ToolAuditStatus = "rejected"
	ToolAuditCancelled ToolAuditStatus = "cancelled"
)

var errToolAudit = errors.New("工具审计暂不可用")

// ToolCompletion 是已经返回给循环的结果。取消时未收到结果则只记录状态。
type ToolCompletion struct {
	Status ToolAuditStatus
	Result *string
}

// ToolAuditor 在执行前登记工具调用，返回持久化终态及模型续跑所需结果的函数。
type ToolAuditor func(ctx context.Context, tool, invocationID, parentID string) (func(ToolCompletion) error, error)

// WithToolAuditor 将轮次审计传递给主 Agent 与子 Agent。
func WithToolAuditor(ctx context.Context, auditor ToolAuditor) context.Context {
	return context.WithValue(ctx, ctxKey("tool_auditor"), auditor)
}

func beginToolAudit(ctx, callCtx context.Context, tool string) (func(ToolCompletion) error, error) {
	auditor, _ := ctx.Value(ctxKey("tool_auditor")).(ToolAuditor)
	if auditor == nil {
		return func(ToolCompletion) error { return nil }, nil
	}
	return auditor(callCtx, tool, ToolInvocationID(callCtx), ToolInvocationID(ctx))
}

func toolAuditStatus(err error) ToolAuditStatus {
	switch {
	case err == nil:
		return ToolAuditSucceeded
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return ToolAuditCancelled
	default:
		return ToolAuditFailed
	}
}
