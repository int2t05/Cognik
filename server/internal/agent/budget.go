// Package agent 限制单轮对话与其子任务共用的调用开销。
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"cognik/internal/agent/llm"
	"cognik/internal/shared/pkg/textutil"
)

const (
	ctxKeyBudget         ctxKey = "budget"
	ctxKeyBudgetRecorder ctxKey = "budget_recorder"
)

// BudgetState 记录剩余额度和已扣费的稳定工具调用标识。
type BudgetState struct {
	TokensLeft   int
	ToolsLeft    int
	ChargedTools []string
}

// BudgetRecorder 在外部请求或工具执行前保存扣减后的余额。
type BudgetRecorder func(context.Context, BudgetState) error

// WithBudgetRecorder 让父循环和并行子 Agent 共用同一个预算持久化入口。
func WithBudgetRecorder(ctx context.Context, record BudgetRecorder) context.Context {
	return context.WithValue(ctx, ctxKeyBudgetRecorder, record)
}

type turnBudget struct {
	mu     sync.Mutex
	state  BudgetState
	record BudgetRecorder
}

// commit 调用方持有预算锁。持久化失败时保持本地余额并阻止调用。
func (b *turnBudget) commit(ctx context.Context, next BudgetState) error {
	if b.record != nil {
		if err := b.record(ctx, next); err != nil {
			return fmt.Errorf("保存本轮使用额度失败: %w", err)
		}
	}
	b.state = next
	return nil
}

// reserveInput 按本地估算值扣除模型输入预算。
func reserveInput(ctx context.Context, messages []*llm.Message, tools []llm.OpenAITool) error {
	budget, _ := ctx.Value(ctxKeyBudget).(*turnBudget)
	if budget == nil {
		return nil
	}
	input, err := json.Marshal(struct {
		Messages []*llm.Message
		Tools    []llm.OpenAITool
	}{messages, tools})
	if err != nil {
		return err
	}
	cost := textutil.EstimateTokens(string(input))
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if cost > budget.state.TokensLeft {
		return fmt.Errorf("已达到本轮模型输入预算")
	}
	next := budget.state
	next.TokensLeft -= cost
	return budget.commit(ctx, next)
}

func reserveTool(ctx context.Context) error {
	budget, _ := ctx.Value(ctxKeyBudget).(*turnBudget)
	if budget == nil {
		return nil
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	invocation := ToolInvocationID(ctx)
	if invocation != "" && slices.Contains(budget.state.ChargedTools, invocation) {
		return nil
	}
	if budget.state.ToolsLeft == 0 {
		return fmt.Errorf("已达到本轮工具调用上限")
	}
	next := budget.state
	next.ToolsLeft--
	if invocation != "" {
		next.ChargedTools = append(slices.Clone(next.ChargedTools), invocation)
	}
	return budget.commit(ctx, next)
}
