// Package agent 提供互动对话的知识缺口采集入口。
package agent

import (
	"cognik/internal/shared/pkg/identity"
	"context"

	"cognik/internal/shared/pkg/textutil"
)

const ctxKeyLocalKnowledge ctxKey = "local_knowledge"

// WithQuestionScope 将原问题的外部检索限制传给子任务，改写不能解除限制。
func WithQuestionScope(ctx context.Context, question string) context.Context {
	if textutil.LocalKnowledgeOnly(question) {
		return WithLocalKnowledge(ctx)
	}
	return ctx
}

// WithLocalKnowledge 恢复随用户消息保存的检索范围。
func WithLocalKnowledge(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyLocalKnowledge, true)
}

// LocalKnowledgeOnly 同时检查原问题和实际发送给工具的内容。
func LocalKnowledgeOnly(ctx context.Context, query string) bool {
	kb, _ := identity.Library(ctx)
	return kb > 0 || ctx.Value(ctxKeyLocalKnowledge) == true || textutil.LocalKnowledgeOnly(query)
}

const ctxKeyKnowledgeGapRecorder ctxKey = "knowledge_gap_recorder"

// KnowledgeGapRecorder 接收真实检索发现的知识缺口。
type KnowledgeGapRecorder func(context.Context, int64, int64, string) error

// WithKnowledgeGapRecorder 让对话中的知识工具可提交缺口，后台工具默认没有采集入口。
func WithKnowledgeGapRecorder(ctx context.Context, record KnowledgeGapRecorder) context.Context {
	return context.WithValue(ctx, ctxKeyKnowledgeGapRecorder, record)
}

// RecordKnowledgeGap 使用当前认证账号关联检索线索。
func RecordKnowledgeGap(ctx context.Context, kbID int64, query string) error {
	record, _ := ctx.Value(ctxKeyKnowledgeGapRecorder).(KnowledgeGapRecorder)
	if record == nil || LocalKnowledgeOnly(ctx, query) {
		return nil
	}
	return record(ctx, UserIDFromCtx(ctx), kbID, query)
}
