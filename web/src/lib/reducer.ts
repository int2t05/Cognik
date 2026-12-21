// Agent 对话流式事件 reducer（纯函数）。
//
// 从持久化快照恢复，或按序追加实时事件。
// 消息用 parts 数组累积。
// seq 去重保证断线重连不重复。

import type { ChatMessage, MessagePart, SessionStream, SSEEvent, ThreadMessage } from './types'

/** 创建初始会话流状态。 */
export function createSessionStream(): SessionStream {
  return {
    messages: [],
    status: 'idle',
    lastSeq: -1,
  }
}

/** 更新最后一条 assistant 消息。 */
function updateLastAssistant(state: SessionStream, fn: (msg: ChatMessage) => ChatMessage): SessionStream {
  const messages = [...state.messages]
  for (let i = messages.length - 1; i >= 0; i--) {
    if (messages[i].role === 'assistant') {
      messages[i] = fn(messages[i])
      break
    }
  }
  return { ...state, messages }
}

/** reduceStreamEvent 纯函数：处理单个 SSE 事件，返回新状态。 */
export function reduceStreamEvent(state: SessionStream, evt: SSEEvent): SessionStream {
  if (evt.type === 'snapshot' && evt.snapshot) {
    const reply = parseThreadMessage(evt.snapshot)
    const index = state.messages.length - 1
    const previous = state.messages[index]
    if (previous?.role !== 'assistant' || (previous.messageId && previous.messageId !== reply.messageId)) return state
    const messages = [...state.messages]
    messages[index] = { ...reply, id: previous.id }
    const status = reply.status === 'streaming' ? 'streaming' : reply.status === 'error' ? 'error' : 'idle'
    return { ...state, messages, status, lastSeq: evt.seq }
  }
  if (evt.seq <= state.lastSeq) return state
  let s: SessionStream = { ...state, lastSeq: evt.seq }
  const last = state.messages.at(-1)
  if (evt.message_id && last?.role === 'assistant') {
    if (last.messageId && last.messageId !== evt.message_id) return state
    if (!last.messageId) s = updateLastAssistant(s, (msg) => ({ ...msg, messageId: evt.message_id }))
  }

  // 带 task_id 的子 Agent 事件 → 归入对应 dispatch_subagent tool_call 卡片，不混入主 Agent 文本。
  const taskId = evt.task_id
  if (taskId) {
    return updateLastAssistant(s, (msg) => {
      const parts = [...msg.parts]
      // 优先按 task_id 找已映射的卡片；找不到则按 evt.id（ack 阶段，part id 仍是 tool_use_id）。
      let idx = parts.findIndex(p => p.type === 'tool_call' && p.id === taskId)
      if (idx < 0 && evt.id) {
        idx = parts.findIndex(p => p.type === 'tool_call' && p.id === evt.id)
      }
      if (idx < 0) {
        parts.push({
          type: 'tool_call', id: taskId, label: 'dispatch_subagent',
          content: '', status: 'running',
        })
        idx = parts.length - 1
      }
      const part = parts[idx]
      if (part.type !== 'tool_call') return msg
      if (evt.type === 'token' || evt.type === 'reasoning') {
        // 子 Agent 的思考/输出 → 追加到卡片 content
        parts[idx] = { ...part, content: (part.content || '') + (evt.content ?? '') }
      } else if (evt.type === 'tool_call') {
        parts[idx] = { ...part, content: (part.content || '') + '\n[tool_call] ' + (evt.label ?? '') + ': ' + (evt.content ?? '') }
      } else if (evt.type === 'tool_result') {
        // ack tool_result（id=tool_use_id ≠ task_id）：把卡片 id 统一为 task_id（后续事件按 task_id 命中），保持 running。
        // task_completion tool_result（id=task_id）：标记 done + 追加最终结果。
        const isCompletion = evt.id === taskId
        parts[idx] = {
          ...part,
          id: isCompletion ? part.id : taskId,
          status: isCompletion ? 'done' : part.status,
          content: (part.content || '') + (isCompletion ? '\n--- result ---\n' : '\n') + (evt.content ?? ''),
        }
      }
      return { ...msg, parts }
    })
  }

  switch (evt.type) {
    case 'reasoning':
      return updateLastAssistant(s, (msg) => {
        // 合并到最后一个 reasoning part（若最后是 reasoning 则追加，否则新建）
        const parts = [...msg.parts]
        const last = parts[parts.length - 1]
        if (last && last.type === 'reasoning') {
          parts[parts.length - 1] = { ...last, content: last.content + (evt.content ?? '') }
        } else {
          parts.push({ type: 'reasoning', content: evt.content ?? '' })
        }
        return { ...msg, parts }
      })

    case 'token':
      return updateLastAssistant(s, (msg) => {
        // 追加到最后的 text part（若最后是 text 则合并，否则新建）
        const parts = [...msg.parts]
        const last = parts[parts.length - 1]
        if (last && last.type === 'text') {
          parts[parts.length - 1] = { ...last, content: last.content + (evt.content ?? '') }
        } else {
          parts.push({ type: 'text', content: evt.content ?? '' })
        }
        return { ...msg, parts }
      })

    case 'tool_call':
      // pipeline 中间步骤（无 ID，有 Label）→ 追加到最后一个 running tool_call
      if (!evt.id && evt.label) {
        return updateLastAssistant(s, (msg) => {
          const parts = [...msg.parts]
          const last = parts[parts.length - 1]
          if (last && last.type === 'tool_call' && last.status === 'running') {
            parts[parts.length - 1] = { ...last, content: last.content + '\n' + (evt.content ?? '') }
          }
          return { ...msg, parts }
        })
      }
      // 正常 tool_call（有 ID）→ 按 ID 匹配或新建
      return updateLastAssistant(s, (msg) => {
        const parts = [...msg.parts]
        let existing = -1
        if (evt.id) {
          existing = parts.findIndex(p => p.type === 'tool_call' && p.id === evt.id)
        } else {
          for (let i = parts.length - 1; i >= 0; i--) {
            const p = parts[i]
            if (p.type === 'tool_call' && p.status === 'running' && p.label) {
              if (!p.content?.trimEnd().endsWith('}')) {
                existing = i
              }
              break
            }
          }
        }
        if (existing >= 0) {
          parts[existing] = { ...parts[existing], content: (parts[existing].content || '') + (evt.content ?? '') }
        } else {
          parts.push({
            type: 'tool_call', id: evt.id ?? '', label: evt.label ?? '',
            content: evt.content ?? '', status: 'running',
          })
        }
        return { ...msg, parts }
      })

    case 'tool_result':
      // 配对到同 ID 的 tool_call part：更新 status=done + 追加 result content（与后端 \n--- result ---\n 分隔一致）
      return updateLastAssistant(s, (msg) => {
        const parts = [...msg.parts]
        const existing = parts.findIndex(p => p.type === 'tool_call' && p.id === evt.id)
        if (existing >= 0) {
          const toolPart = parts[existing] as Extract<MessagePart, { type: 'tool_call' }>
          parts[existing] = { ...toolPart, status: 'done', content: (toolPart.content || '') + '\n--- result ---\n' + (evt.content ?? '') }
        }
        return { ...msg, parts }
      })

    case 'done': {
      s.status = 'idle'
      const answer = evt.metadata?.answer
      return updateLastAssistant(s, (msg) => ({
        ...msg,
        status: 'done',
        messageId: evt.metadata?.assistant_message_id ?? msg.messageId,
        parts: answer && !msg.parts.some((p) => p.type === 'text')
          ? [...msg.parts, { type: 'text', content: answer }]
          : msg.parts,
      }))
    }

    case 'error':
      s.status = 'error'
      return updateLastAssistant(s, (msg) => ({
        ...msg,
        status: 'error',
        error: evt.error ?? '',
      }))

    default:
      return s
  }
}

/** 从后端 ThreadMessage（parts JSON 字符串）解析为前端 ChatMessage。 */
export function parseThreadMessage(tm: ThreadMessage): ChatMessage {
  let parts: MessagePart[] = []
  try {
    const parsed = JSON.parse(tm.parts)
    parts = Array.isArray(parsed) ? parsed : []
  } catch {
    parts = []
  }
  // 后端状态 → 前端状态映射
  const statusMap: Record<string, ChatMessage['status']> = {
    generating: 'streaming',
    completed: 'done',
    failed: 'error',
    cancelled: 'cancelled',
  }
  return {
    id: String(tm.id),
    messageId: tm.id,
    feedback: tm.feedback,
    role: tm.role as 'user' | 'assistant',
    parts: tm.status === 'failed' || tm.status === 'cancelled'
      ? parts.map((part) => part.type === 'tool_call' && part.status === 'running'
        ? { ...part, status: tm.status === 'cancelled' ? 'cancelled' : 'error' }
        : part)
      : parts,
    status: statusMap[tm.status] ?? (tm.status as ChatMessage['status']),
    error: tm.error || undefined,
  }
}
