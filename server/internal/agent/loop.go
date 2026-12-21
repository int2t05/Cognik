// agent/loop.go：自建 ReAct 循环。
//
// 真异步恢复（fire-and-forget + completion-notification）：
// 循环：LLM 流式生成 → 检测 tool_calls → 派发（Sync 阻塞 / Async 立即返回 Task）
// → 无 tool_calls 但有 pending → waitForAny 等完成 → 注入 user notification 恢复 → 循环。
//
// 异步契约：AsyncTool.Dispatch 立即返回 Task，立即产出 tool_result("task xxx 已派发")
// 满足 Anthropic API（每 tool_use 一个 result）；完成通知是新 user 消息（非第二个 tool_result）。
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"

	"cognik/internal/agent/llm"
)

const (
	defaultMaxStep                = 20
	defaultMaxConsecutiveDispatch = 3
	maxParallelReads              = 4
)

// Loop 自建 ReAct 循环。
type Loop struct {
	modelGetter            func() *llm.ChatModel // 动态获取 ChatModel（热切换安全，不持快照）
	registry               *ToolRegistry
	taskRegistry           *TaskRegistry
	maxStep                int
	maxConsecutiveDispatch int
	instruction            string // 系统提示词（Run 时 prepend 为 SystemMessage）
	loadInstruction        func(context.Context, string) (string, *llm.Message)
	toolInfos              []*llm.ToolInfo // 从 registry 提取，绑给 LLM
	compressor             *Compressor     // 上下文压缩器（nil 时不压缩）
}

// LoopOption Loop 函数选项。
type LoopOption func(*Loop)

// WithCompressor 注入上下文压缩器。
func WithCompressor(c *Compressor) LoopOption {
	return func(l *Loop) { l.compressor = c }
}

// NewLoop 创建循环。
// modelGetter 动态获取 ChatModel（热切换时返回新实例）；maxStep<=0 用默认值。
// instruction 为系统提示词，Run 时 prepend 为首条 SystemMessage。
func NewLoop(modelGetter func() *llm.ChatModel, registry *ToolRegistry, taskRegistry *TaskRegistry, maxStep, maxConsecutiveDispatch int, instruction string, opts ...LoopOption) *Loop {
	if maxStep <= 0 {
		maxStep = defaultMaxStep
	}
	if maxConsecutiveDispatch <= 0 {
		maxConsecutiveDispatch = defaultMaxConsecutiveDispatch
	}
	// 从 registry 提取所有工具的 ToolInfo，供 LLM 决策调用。
	toolInfos := make([]*llm.ToolInfo, 0, len(registry.tools))
	for _, t := range registry.tools {
		if info := t.Info(); info != nil {
			toolInfos = append(toolInfos, info)
		}
	}
	l := &Loop{
		modelGetter:            modelGetter,
		registry:               registry,
		taskRegistry:           taskRegistry,
		maxStep:                maxStep,
		maxConsecutiveDispatch: maxConsecutiveDispatch,
		instruction:            instruction,
		toolInfos:              toolInfos,
	}
	for _, opt := range opts {
		opt(l)
	}
	return l
}

// Run 执行 ReAct 循环，emit 推流式事件，返回最终回答。
// ctx 应为 detached（带超时）— 客户端断开不停止生成。
func (l *Loop) Run(ctx context.Context, messages []*llm.Message, emit EventSink) (string, error) {
	var compressor *TurnCompressor
	if l.compressor != nil {
		compressor = l.compressor.NewTurn()
	}
	resume, _ := ctx.Value(ctxKeyExecutionResume).(*ExecutionResume)
	var firstSearch *llm.Message
	// 恢复时沿用模型断点，只有新轮次读取目录。
	if resume == nil && (len(messages) == 0 || messages[0].Role != llm.System) {
		instruction := l.instruction
		if l.loadInstruction != nil {
			var question string
			if l.maxStep > 1 && l.registry.Get("kb") != nil && len(messages) > 0 && messages[len(messages)-1].Role == llm.User {
				question = messages[len(messages)-1].Content
			}
			instruction, firstSearch = l.loadInstruction(ctx, question)
		}
		if instruction != "" {
			messages = append([]*llm.Message{llm.SystemMessage(instruction)}, messages...)
		}
	}
	var pending []*Task
	pendingAudits := make(map[*Task]func(ToolCompletion) error)
	addPending := func(task *Task, finish func(ToolCompletion) error) {
		pending = append(pending, task)
		pendingAudits[task] = finish
		if l.taskRegistry != nil {
			l.taskRegistry.Register(task)
		}
		if task.start != nil {
			go task.start()
			task.start = nil
		}
	}
	consecutiveDispatches := 0
	// 所有退出路径 cancel 未完成后台任务（无 goroutine 泄漏）。
	defer func() {
		for _, t := range pending {
			t.Cancel()
			if finish := pendingAudits[t]; finish != nil {
				_ = finish(ToolCompletion{Status: toolAuditStatus(t.Err)})
			}
		}
	}()

	startStep := 0
	if resume != nil {
		startStep = resume.Step.Number
		for _, saved := range resume.Pending {
			task, err := l.restoreTask(ctx, saved, emit)
			if err != nil {
				return "", err
			}
			addPending(task, saved.Finish)
		}
	}
	for step := startStep; step < l.maxStep; step++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		if err := checkLibrary(ctx); err != nil {
			return "", err
		}
		emit(AgentEvent{Type: EventModelStep, Step: step})
		var msg *llm.Message
		replaying := resume != nil && step == startStep
		if replaying {
			messages, msg = resume.Step.Input, resume.Step.Output
			if msg.ReasoningContent != "" {
				emit(AgentEvent{Type: EventReasoning, Content: msg.ReasoningContent})
			}
			if msg.Content != "" {
				emit(AgentEvent{Type: EventToken, Content: msg.Content})
			}
		} else {
			// 指定目录的检索直接进入常规工具调度，沿用步骤断点、审计和恢复。
			if step == 0 && firstSearch != nil {
				msg = firstSearch
			} else if step == 1 && firstSearch != nil {
				if address := directSourceURL(firstSearch, messages[len(messages)-1]); address != "" {
					msg = llm.AssistantMessage(address, nil)
					emit(AgentEvent{Type: EventToken, Content: address})
				}
			}
			if msg == nil {
				if compressor != nil {
					messages = compressor.Compress(ctx, messages)
				}
				var err error
				msg, err = l.drainModelStream(ctx, messages, emit)
				if err != nil {
					return "", err
				}
			}
			checkpoint := ModelStep{Number: step, Input: messages, Output: msg}
			for _, task := range pending {
				checkpoint.Pending = append(checkpoint.Pending, PendingTask{ID: task.ID, InvocationID: task.InvocationID, ToolCallID: task.ToolCallID})
			}
			if err := recordModelStep(ctx, checkpoint); err != nil {
				return "", errors.New("保存模型步骤失败")
			}
		}
		messages = append(messages, msg)

		// 无 tool_calls → 准备结束；有 pending 则等完成通知注入后继续。
		if len(msg.ToolCalls) == 0 {
			if len(pending) == 0 {
				return msg.Content, nil
			}
			// LLM 想停但后台在跑 → 等下一个完成，注入 user notification，继续循环。
			completed, wErr := waitForAny(ctx, pending)
			if wErr != nil {
				return "", wErr
			}
			finish := pendingAudits[completed]
			pending = removeTask(pending, completed)
			delete(pendingAudits, completed)
			notification := fmt.Sprintf(
				"<task-notification>\n<task-id>%s</task-id>\n<tool-use-id>%s</tool-use-id>\n<status>%s</status>\n<result>%s</result>\n</task-notification>\n注意：结果已展示给用户，不要复述子代理的输出，直接基于结果继续回答用户问题。",
				completed.ID, completed.ToolCallID, completed.Status, completed.Result)
			if finish != nil && finish(ToolCompletion{Status: toolAuditStatus(completed.Err), Result: &notification}) != nil {
				return "", errToolAudit
			}
			// user 消息（非 tool_result）— 满足 API 契约。
			messages = append(messages, llm.UserMessage(notification))
			// 完成事件带 TaskID，前端归入 dispatch_subagent 卡片（不混入主 Agent 文本）。
			emit(AgentEvent{Type: EventToolCall, ID: completed.ID, Label: "task_completion", TaskID: completed.ID})
			emit(AgentEvent{Type: EventToolResult, ID: completed.ID, Content: completed.Result, TaskID: completed.ID})
			consecutiveDispatches = 0
			continue
		}

		// 相邻只读调用可以重叠执行，对模型仍按发起顺序返回结果。
		type readResult struct {
			id, content string
			events      []AgentEvent
			err         error
		}
		var reads []<-chan readResult
		publishResult := func(id, result string) {
			messages = append(messages, llm.ToolMessage(result, id))
			emit(AgentEvent{Type: EventToolResult, ID: id, Content: result})
		}
		flushReads := func() error {
			var err error
			for _, done := range reads {
				result := <-done
				if result.err != nil {
					err = result.err
				}
				if err == nil {
					for _, event := range result.events {
						emit(event)
					}
					publishResult(result.id, result.content)
				}
			}
			reads = reads[:0]
			return err
		}

		for index, tc := range msg.ToolCalls {
			tool := l.registry.Get(tc.Function.Name)
			reader, isRead := tool.(RetryableReadTool)
			parallel := !replaying && len(msg.ToolCalls) > 1 && isRead && reader.CanRetryRead(tc.Function.Arguments)
			if !parallel || len(reads) == maxParallelReads {
				if err := flushReads(); err != nil {
					return "", err
				}
			}
			callCtx := WithToolInvocation(ctx, step, index)
			if err := reserveTool(callCtx); err != nil {
				if readErr := flushReads(); readErr != nil {
					return "", readErr
				}
				return "", err
			}
			if replaying {
				if saved, found := resume.Tasks[ToolInvocationID(callCtx)]; found {
					task, err := l.restoreTask(callCtx, saved, emit)
					if err != nil {
						return "", err
					}
					emit(AgentEvent{Type: EventToolCall, ID: tc.ID, Label: tc.Function.Name, Content: tc.Function.Arguments})
					messages = append(messages, dispatchAcknowledgment(task, tc.ID, emit))
					addPending(task, saved.Finish)
					consecutiveDispatches++
					continue
				}
				if result, called := resume.Calls[ToolInvocationID(callCtx)]; called {
					messages = append(messages, llm.ToolMessage(result, tc.ID))
					emit(AgentEvent{Type: EventToolCall, ID: tc.ID, Label: tc.Function.Name, Content: tc.Function.Arguments})
					emit(AgentEvent{Type: EventToolResult, ID: tc.ID, Content: result})
					continue
				}
			}
			toolName := "unknown"
			if tool != nil {
				toolName = tc.Function.Name
			}
			var retry ReadRetry
			if replaying {
				retry = resume.ReadRetries[ToolInvocationID(callCtx)]
			}
			var finishAudit func(ToolCompletion) error
			var err error
			if retry != nil {
				reader, ok := tool.(RetryableReadTool)
				if !ok || !reader.CanRetryRead(tc.Function.Arguments) {
					return "", errors.New("检索操作无法安全重试")
				}
				finishAudit, err = retry(callCtx)
			} else {
				finishAudit, err = beginToolAudit(ctx, callCtx, toolName)
			}
			if err != nil {
				_ = flushReads()
				return "", errToolAudit
			}
			emit(AgentEvent{Type: EventToolCall, ID: tc.ID, Label: tc.Function.Name, Content: tc.Function.Arguments})
			if tool == nil {
				errMsg := fmt.Sprintf("工具 '%s' 不存在", tc.Function.Name)
				if err := finishAudit(ToolCompletion{Status: ToolAuditRejected, Result: &errMsg}); err != nil {
					return "", errToolAudit
				}
				// LLM 幻觉调用了不存在的工具 → 返回错误 result，让 LLM 自我纠正。
				messages = append(messages, llm.ToolMessage(errMsg, tc.ID))
				emit(AgentEvent{Type: EventToolResult, ID: tc.ID, Content: errMsg})
				continue
			}
			switch t := tool.(type) {
			case SyncTool:
				if parallel {
					done := make(chan readResult, 1)
					reads = append(reads, done)
					go func() {
						result := readResult{id: tc.ID}
						result.content, result.err = callSyncTool(callCtx, t, tc.Function.Arguments, func(event AgentEvent) {
							result.events = append(result.events, event)
						}, finishAudit)
						done <- result
					}()
					continue
				}
				result, err := callSyncTool(callCtx, t, tc.Function.Arguments, emit, finishAudit)
				if err != nil {
					return "", err
				}
				publishResult(tc.ID, result)
			case AsyncTool:
				taskCtx, cancel := context.WithCancel(WithExecutionResume(callCtx, nil))
				task, dErr := t.Dispatch(taskCtx, tc.Function.Arguments, emit)
				if dErr != nil {
					cancel()
					ack := "派发失败: " + dErr.Error()
					if err := finishAudit(ToolCompletion{Status: toolAuditStatus(dErr), Result: &ack}); err != nil {
						return "", errToolAudit
					}
					messages = append(messages, llm.ToolMessage(ack, tc.ID))
					emit(AgentEvent{Type: EventToolResult, ID: tc.ID, Content: ack})
					continue
				}
				task.ToolCallID = tc.ID // 映射回 tool_use_id（notification 用）
				task.InvocationID = ToolInvocationID(callCtx)
				task.cancel = cancel
				if err := recordTaskDispatch(taskCtx, task, tc.Function.Arguments); err != nil {
					task.Cancel()
					_ = finishAudit(ToolCompletion{Status: ToolAuditFailed})
					return "", fmt.Errorf("保存子任务派发失败: %w", err)
				}
				messages = append(messages, dispatchAcknowledgment(task, tc.ID, emit))
				addPending(task, finishAudit)
				consecutiveDispatches++
			default:
				if err := finishAudit(ToolCompletion{Status: ToolAuditRejected}); err != nil {
					return "", errToolAudit
				}
				return "", fmt.Errorf("工具暂不可用")
			}
		}
		if err := flushReads(); err != nil {
			return "", err
		}

		// 守卫：连续派发不等待，防 LLM 无限 dispatch 烧步数。
		if consecutiveDispatches > l.maxConsecutiveDispatch {
			messages = append(messages, llm.UserMessage(
				fmt.Sprintf("你已有 %d 个后台任务在运行。请等待它们完成后再派发新任务。", len(pending))))
			consecutiveDispatches = 0
		}
		// 循环回到 LLM：可继续调同步工具或派发更多子 Agent。
	}
	return "", errors.New("超过最大步数")
}

// callSyncTool 持久化工具终态后再把结果交给模型。
func callSyncTool(ctx context.Context, tool SyncTool, arguments string, emit EventSink, finish func(ToolCompletion) error) (string, error) {
	result, callErr := tool.Call(ctx, arguments, emit)
	if callErr != nil {
		result = "错误: " + callErr.Error()
	}
	if err := finish(ToolCompletion{Status: toolAuditStatus(callErr), Result: &result}); err != nil {
		return "", errToolAudit
	}
	return result, nil
}

// restoreTask 沿用持久化的任务身份和子循环断点，启动机制与正常派发一致。
func (l *Loop) restoreTask(ctx context.Context, saved RecoveredTask, emit EventSink) (*Task, error) {
	if saved.Status != "" {
		return restoreCompletedTask(saved), nil
	}
	tool, ok := l.registry.Get("dispatch_subagent").(AsyncTool)
	if !ok {
		return nil, errors.New("子任务派发工具不可用")
	}
	ctx = WithExecutionResume(WithRestoredInvocation(ctx, saved.InvocationID), saved.Resume)
	taskCtx, cancel := context.WithCancel(ctx)
	task, err := tool.Dispatch(taskCtx, saved.Arguments, emit)
	if err != nil {
		cancel()
		return nil, err
	}
	task.ID, task.InvocationID, task.ToolCallID, task.cancel = saved.ID, saved.InvocationID, saved.ToolCallID, cancel
	return task, nil
}

// dispatchAcknowledgment 为工具调用提供独立确认，完成通知在父循环等待后发送。
func dispatchAcknowledgment(task *Task, toolCallID string, emit EventSink) *llm.Message {
	ack := fmt.Sprintf("task %s 已派发，运行中", task.ID)
	emit(AgentEvent{Type: EventToolResult, ID: toolCallID, Content: ack, TaskID: task.ID})
	return llm.ToolMessage(ack, toolCallID)
}

// drainModelStream 排空 LLM 流式输出：emit reasoning/token 事件，返回聚合完整 message。
// 用 llm.ConcatMessages 聚合 tool_calls 增量（按 Index 拼 Arguments，处理流式 delta）。
func (l *Loop) drainModelStream(ctx context.Context, messages []*llm.Message, emit EventSink) (*llm.Message, error) {
	m := l.modelGetter()
	if m == nil {
		return nil, errors.New("ChatModel 未初始化")
	}
	// 工具描述透明转成 OpenAI tools 字段，直接传入 Stream——无 WithTools 黑盒。
	var tools []llm.OpenAITool
	if len(l.toolInfos) > 0 {
		var err error
		infos := l.toolInfos
		// 每轮单独筛选，不能改变其他会话的工具列表。
		if LocalKnowledgeOnly(ctx, "") {
			infos = make([]*llm.ToolInfo, 0, len(l.toolInfos))
			for _, info := range l.toolInfos {
				if info.Name != "web_search" && info.Name != "web_fetch" {
					infos = append(infos, info)
				}
			}
		}
		tools, err = llm.ToOpenAITools(infos)
		if err != nil {
			return nil, fmt.Errorf("转换工具失败: %w", err)
		}
	}
	input, sources := articleSources(messages)
	reader, err := m.Stream(ctx, compactRepeatedArticles(input), tools)
	if err != nil {
		return nil, fmt.Errorf("LLM 流式调用失败: %w", err)
	}
	msg, err := drainStream(ctx, reader, emit, numericSeparator(messages))
	if err == nil && sources != "" && len(msg.ToolCalls) == 0 && msg.Content != "" {
		msg.Content += sources
		emit(AgentEvent{Type: EventToken, Content: sources})
	}
	return msg, err
}

// 仅对本轮明确要求纯数值输出的请求统一逗号，不改写普通正文和工具回执。
var numericOnly = regexp.MustCompile(`(?:只|仅)(?:输出|返回|给出|答)(?:数值|数字|金额|时长|月数|数额)`)
var commaRequest = regexp.MustCompile(`(?:^|[，,；;。？！?!：:\s])(?:各项|两项|多项|数值|数字)?(?:之间|间)?(?:请|只|仅)?(?:用|以|使用)(?:一个)?(英文|半角|中文|全角)逗号`)

func numericSeparator(messages []*llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != llm.User {
			continue
		}
		text := messages[i].Content
		if strings.Count(text, "逗号") != 1 || !numericOnly.MatchString(text) {
			return ""
		}
		match := commaRequest.FindStringSubmatch(text)
		if match == nil {
			return ""
		}
		if match[1] == "英文" || match[1] == "半角" {
			return ","
		}
		return "，"
	}
	return ""
}

// drainStream 排空 StreamReader，emit 事件，ConcatMessages 聚合完整 message。
func drainStream(ctx context.Context, reader *llm.StreamReader[*llm.Message], emit EventSink, separator string) (*llm.Message, error) {
	defer reader.Close()
	var chunks []*llm.Message
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		msg, err := reader.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if msg.ReasoningContent != "" {
			emit(AgentEvent{Type: EventReasoning, Content: msg.ReasoningContent})
		}
		if msg.Content != "" {
			switch separator {
			case ",":
				msg.Content = strings.ReplaceAll(msg.Content, "，", ",")
			case "，":
				msg.Content = strings.ReplaceAll(msg.Content, ",", "，")
			}
			emit(AgentEvent{Type: EventToken, Content: msg.Content})
		}
		chunks = append(chunks, msg)
	}
	if len(chunks) == 0 {
		return &llm.Message{Role: llm.Assistant}, nil
	}
	merged, err := llm.ConcatMessages(chunks)
	if err != nil {
		return nil, fmt.Errorf("聚合流式回复失败: %w", err)
	}
	return merged, nil
}

// waitForAny 阻塞到 pending 中任意 task 完成或 ctx 取消。
// 用 reflect.Select 多路复用所有 task.done channel，无额外 goroutine，无泄漏。
func waitForAny(ctx context.Context, tasks []*Task) (*Task, error) {
	cases := make([]reflect.SelectCase, len(tasks)+1)
	for i, t := range tasks {
		cases[i] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(t.done)}
	}
	cases[len(tasks)] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())}

	chosen, _, _ := reflect.Select(cases)
	if chosen == len(tasks) {
		return nil, ctx.Err()
	}
	return tasks[chosen], nil
}

// removeTask 从切片移除指定 task（返回新切片，保持顺序）。
func removeTask(tasks []*Task, target *Task) []*Task {
	out := make([]*Task, 0, len(tasks)-1)
	for _, t := range tasks {
		if t != target {
			out = append(out, t)
		}
	}
	return out
}
