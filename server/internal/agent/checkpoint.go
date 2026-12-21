// Package agent 定义模型语义步骤的持久化边界。
package agent

import (
	"context"

	"cognik/internal/agent/llm"
)

const (
	ctxKeyModelStepRecorder ctxKey = "model_step_recorder"
	ctxKeyExecutionResume   ctxKey = "execution_resume"
)

// ModelStep 是模型响应边界上的执行状态。
type ModelStep struct {
	Number  int
	Input   []*llm.Message
	Output  *llm.Message
	Pending []PendingTask
}

// ExecutionResume 提供当前步骤及原调用的已持久化状态。
type ExecutionResume struct {
	Step        ModelStep
	Calls       map[string]string
	Tasks       map[string]RecoveredTask
	Pending     []RecoveredTask
	Budget      *BudgetState
	ReadRetries map[string]ReadRetry
}

// ReadRetry 重新打开原调用审计，返回同一记录的结果提交函数。
type ReadRetry func(context.Context) (func(ToolCompletion) error, error)

// PendingTask 保存父循环等待的任务与模型调用关系。
type PendingTask struct {
	ID           string `json:"id"`
	InvocationID string `json:"invocation_id"`
	ToolCallID   string `json:"tool_call_id"`
}

// RecoveredTask 保存重新接入父循环所需的终态或子循环断点。
type RecoveredTask struct {
	PendingTask
	Status    string
	Result    string
	Arguments string
	Resume    *ExecutionResume
	Finish    func(ToolCompletion) error
}

const ctxKeyTaskResultRecorder ctxKey = "task_result_recorder"
const ctxKeyTaskDispatchRecorder ctxKey = "task_dispatch_recorder"

// TaskDispatchRecorder 在子任务开始前保存身份、原参数和模型调用关联。
type TaskDispatchRecorder func(context.Context, PendingTask, string) error

// WithTaskDispatchRecorder 绑定子任务派发的持久化入口。
func WithTaskDispatchRecorder(ctx context.Context, record TaskDispatchRecorder) context.Context {
	return context.WithValue(ctx, ctxKeyTaskDispatchRecorder, record)
}

func recordTaskDispatch(ctx context.Context, task *Task, arguments string) error {
	record, _ := ctx.Value(ctxKeyTaskDispatchRecorder).(TaskDispatchRecorder)
	if record == nil {
		return nil
	}
	return record(ctx, PendingTask{ID: task.ID, InvocationID: task.InvocationID, ToolCallID: task.ToolCallID}, arguments)
}

// TaskResultRecorder 在子任务唤醒父循环前保存终态。
type TaskResultRecorder func(ctx context.Context, invocationID, taskID, status, result string) error

// WithTaskResultRecorder 将子任务终态写入回复的执行记录。
func WithTaskResultRecorder(ctx context.Context, record TaskResultRecorder) context.Context {
	return context.WithValue(ctx, ctxKeyTaskResultRecorder, record)
}

func recordTaskResult(ctx context.Context, taskID, status, result string) error {
	record, _ := ctx.Value(ctxKeyTaskResultRecorder).(TaskResultRecorder)
	if record == nil {
		return nil
	}
	return record(ctx, ToolInvocationID(ctx), taskID, status, result)
}

// WithExecutionResume 将已恢复的步骤传给对应的 Agent 循环。
func WithExecutionResume(ctx context.Context, resume *ExecutionResume) context.Context {
	return context.WithValue(ctx, ctxKeyExecutionResume, resume)
}

// ModelStepRecorder 记录一次已完成的模型调用。父调用标识区分并发子 Agent。
type ModelStepRecorder func(ctx context.Context, invocationID string, step ModelStep) error

// WithModelStepRecorder 让主循环和子循环共用回复的持久化入口。
func WithModelStepRecorder(ctx context.Context, record ModelStepRecorder) context.Context {
	return context.WithValue(ctx, ctxKeyModelStepRecorder, record)
}

func recordModelStep(ctx context.Context, step ModelStep) error {
	record, _ := ctx.Value(ctxKeyModelStepRecorder).(ModelStepRecorder)
	if record == nil {
		return nil
	}
	return record(ctx, ToolInvocationID(ctx), step)
}
