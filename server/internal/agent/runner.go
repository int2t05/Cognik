// agent/runner.go：AgentRunner 跑 ReAct 循环 → 事件 channel（生产者）。
//
// 一个 goroutine 跑 Loop.Run，emit 转发到 <-chan AgentEvent。
//
// 生产者与交付渠道（runtime.Gateway）解耦：runner 只产出事件，
// 由 chat 层订阅并 Publish 到网关。独立 ctx 保证客户端断开后生成继续跑完并落库。
package agent

import (
	"context"
	"time"

	"cognik/internal/agent/llm"
	"cognik/internal/infra/metrics"
)

// AgentRunner 跑 ReAct 循环并产出事件流（生产者）。
type AgentRunner struct {
	loop       *Loop
	inputLimit int
	toolLimit  int
}

// NewAgentRunner 创建 runner。
func NewAgentRunner(loop *Loop) *AgentRunner {
	return &AgentRunner{loop: loop}
}

// WithTurnLimits 设置单轮会话的输入和工具调用上限，子任务继承同一预算。
func (r *AgentRunner) WithTurnLimits(inputLimit, toolLimit int) *AgentRunner {
	r.inputLimit = inputLimit
	r.toolLimit = toolLimit
	return r
}

// ReadCommittedToolResult 通过原工具核对一次中断调用的业务凭证。
func (r *AgentRunner) ReadCommittedToolResult(ctx context.Context, call llm.ToolCall) (string, bool, error) {
	reader, ok := r.loop.registry.Get(call.Function.Name).(ToolReceiptReader)
	if !ok {
		return "", false, nil
	}
	return reader.ReadCommittedResult(ctx, call.Function.Arguments)
}

// CanRetryToolRead 查询当前工具对原参数的重试声明。
func (r *AgentRunner) CanRetryToolRead(call llm.ToolCall) bool {
	reader, ok := r.loop.registry.Get(call.Function.Name).(RetryableReadTool)
	return ok && reader.CanRetryRead(call.Function.Arguments)
}

// Stream 跑 ReAct 循环，返回事件 channel。
// ctx 应为 detached（带超时）— 客户端断开不停止生成。
func (r *AgentRunner) Stream(ctx context.Context, input []*llm.Message) (<-chan AgentEvent, error) {
	out := make(chan AgentEvent, 1024)
	if r.inputLimit > 0 && r.toolLimit > 0 {
		state := BudgetState{TokensLeft: r.inputLimit, ToolsLeft: r.toolLimit}
		if resume, _ := ctx.Value(ctxKeyExecutionResume).(*ExecutionResume); resume != nil && resume.Budget != nil {
			state.TokensLeft = min(state.TokensLeft, resume.Budget.TokensLeft)
			state.ToolsLeft = min(state.ToolsLeft, resume.Budget.ToolsLeft)
			state.ChargedTools = resume.Budget.ChargedTools
		}
		record, _ := ctx.Value(ctxKeyBudgetRecorder).(BudgetRecorder)
		ctx = context.WithValue(ctx, ctxKeyBudget, &turnBudget{state: state, record: record})
		ctx = llm.WithInputReservation(ctx, reserveInput)
	}

	// 生产者：Loop.Run 内部通过 emit 推 reasoning/token/tool_call/tool_result 事件。
	// Loop.Run 返回后 emit done（或 error），然后关闭 channel。
	// 阻塞发送（背压）：慢消费者暂停 Loop 生成，不丢事件；ctx 取消时解除阻塞防死锁。
	go func() {
		defer close(out)
		emit := func(evt AgentEvent) {
			select {
			case out <- evt:
			case <-ctx.Done(): // ctx 取消时不再阻塞，防死锁
			}
		}
		started := time.Now()
		_, err := r.loop.Run(ctx, input, emit)
		metrics.Observe(metrics.AgentRun, started, err)
		if err != nil {
			emit(AgentEvent{Type: EventError, Error: err.Error()})
			return
		}
		// 最终回答已通过 emit(EventToken) 流式推送；done 事件触发 chat 层落库。
		emit(AgentEvent{Type: EventDone})
	}()

	return out, nil
}
