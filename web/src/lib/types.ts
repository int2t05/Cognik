// Agent 对话前端类型定义。
//
// 消息是 parts 数组，每个 part 有类型 + 内容 + 状态。

/** 消息部件（辨别联合）。 */
export type MessagePart =
  | { type: 'text'; content: string }
  | { type: 'reasoning'; content: string }
  | { type: 'tool_call'; id: string; label: string; content: string; status: 'running' | 'done' | 'error' | 'cancelled' }
  | { type: 'tool_result'; id: string; label: string; content: string; status: 'done' }

/** 消息状态。 */
export type MessageStatus = 'idle' | 'streaming' | 'done' | 'error' | 'cancelled'

/** 用户对已保存回答的反馈。 */
export type Feedback = 0 | 1 | 2

/** 聊天消息。 */
export interface ChatMessage {
  id: string
  role: 'user' | 'assistant'
  parts: MessagePart[]
  status: MessageStatus
  error?: string
  messageId?: number
  feedback?: Feedback
}

/** 会话流状态。 */
export interface SessionStream {
  messages: ChatMessage[]
  status: 'idle' | 'streaming' | 'error'
  lastSeq: number
}

/** SSE 事件。 */
export interface SSEEvent {
  type: string
  seq: number
  content?: string
  id?: string
  label?: string
  task_id?: string
  message_id?: number
  snapshot?: ThreadMessage
  error?: string
  metadata?: {
    answer?: string
    assistant_message_id?: number
  }
}

/** 对话线程。 */
export interface Thread {
  library_id?: number
  id: number
  title: string
}

/** 线程详情（含消息）。 */
export interface ThreadDetail extends Thread {
  messages: ThreadMessage[]
  model_usage?: {
    calls: number
    reported_calls: number
    input_tokens: number
    output_tokens: number
    cache_reported_calls: number
    cached_input_tokens: number
    uncached_input_tokens: number
  }
}

/** 线程消息（parts 为 JSON 字符串）。 */
export interface ThreadMessage {
  id: number
  role: string
  parts: string
  status: string
  error: string
  created_at: string
  feedback?: Feedback
  last_seq?: number
}
