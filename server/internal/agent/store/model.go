// Package store 提供 Agent 对话数据的独立存储（SQLite）。
//
// 与业务 PostgreSQL 隔离：agent 对话数据（threads/messages）存 SQLite（data/agent.db），
// 不混入业务库。对标 agent-starter ChatStore 接口 + AI SDK UIMessage parts 模型。
package store

import "time"

// Thread Agent 对话线程（对标 AI SDK ChatThread）。
type Thread struct {
	LibraryID int64     `gorm:"not null;default:0;<-:create" json:"library_id"`
	ID        int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	UserID    int64     `gorm:"index:idx_thread_user;not null" json:"user_id"`
	Title     string    `gorm:"type:text;not null;default:'新对话'" json:"title"`
	CreatedAt time.Time `gorm:"not null;index:idx_thread_created" json:"created_at"`
	UpdatedAt time.Time `gorm:"not null" json:"updated_at"`
}

func (Thread) TableName() string { return "threads" }

// 消息状态常量。
const (
	MessageStatusGenerating = "generating"
	MessageStatusCompleted  = "completed"
	MessageStatusFailed     = "failed"
	MessageStatusCancelled  = "cancelled"
)

// Message Agent 对话消息（parts 数组模型，对标 AI SDK UIMessage）。
// Parts 存 JSON 数组：[{type:"text",content:"..."},{type:"reasoning",...},{type:"tool_call",...}]
type Message struct {
	LocalOnly           bool       `gorm:"not null;default:false" json:"-"` // 用户问题的公开检索限制，供追问和中断恢复使用
	ID                  int64      `gorm:"primaryKey;autoIncrement" json:"id"`
	ThreadID            int64      `gorm:"not null;index:idx_msg_thread;index:idx_msg_thread_history,priority:1" json:"thread_id"`
	Role                string     `gorm:"type:varchar(16);not null" json:"role"`        // user / assistant
	Parts               string     `gorm:"type:text;not null;default:'[]'" json:"parts"` // JSON 数组
	Status              string     `gorm:"type:varchar(16);not null;default:completed" json:"status"`
	Error               string     `gorm:"type:text" json:"error"`
	CreatedAt           time.Time  `gorm:"not null;index:idx_msg_thread_history,priority:2" json:"created_at"`
	RetrievalConfidence *float64   `json:"retrieval_confidence,omitempty" gorm:"column:retrieval_rerank_score"` // 最近一次重排的首位分数，单列避免混入历史启发式分数
	Feedback            int16      `gorm:"not null;default:0" json:"feedback"`
	LastSeq             int        `gorm:"not null;default:-1" json:"last_seq"` // 已落库快照包含的最后事件序号
	TurnID              string     `json:"-"`                                   // 新轮次的持久化标识
	AuthSessionID       string     `json:"-"`                                   // 恢复前校验原登录会话
	ModelUsage          ModelUsage `gorm:"embedded" json:"-"`
	MemoryQuestionID    int64      `gorm:"-" json:"-"` // 完成回复时用于登记记忆任务
}

func (Message) TableName() string { return "messages" }

// MemoryJob 引用已保存的问答，领用版本用于防止过期任务覆盖当前任务状态。
type MemoryJob struct {
	ReplyID      int64     `gorm:"primaryKey;autoIncrement:false"`
	ThreadID     int64     `gorm:"not null;index"`
	QuestionID   int64     `gorm:"not null"`
	AvailableAt  time.Time `gorm:"not null;index"`
	ClaimVersion int64     `gorm:"not null;default:0"`
	Attempts     int       `gorm:"not null;default:0"`
}

// ModelUsage 累计记录已调用次数、有回执的用量及已知的输入缓存分项。
type ModelUsage struct {
	Calls               int64 `gorm:"column:model_calls;not null;default:0" json:"calls"`
	ReportedCalls       int64 `gorm:"not null;default:0" json:"reported_calls"`
	InputTokens         int64 `gorm:"not null;default:0" json:"input_tokens"`
	OutputTokens        int64 `gorm:"not null;default:0" json:"output_tokens"`
	CacheReportedCalls  int64 `gorm:"not null;default:0" json:"cache_reported_calls"`
	CachedInputTokens   int64 `gorm:"not null;default:0" json:"cached_input_tokens"`
	UncachedInputTokens int64 `gorm:"not null;default:0" json:"uncached_input_tokens"`
}

// ToolCallTrace 保存执行状态和调用关系。原始工具参数、结果和错误正文不进入审计表。
type ToolCallTrace struct {
	ID                 int64      `gorm:"primaryKey;autoIncrement;index:idx_trace_thread_cursor,priority:2" json:"id"`
	ThreadID           int64      `gorm:"not null;index:idx_trace_thread_cursor,priority:1" json:"thread_id"`
	ReplyID            int64      `gorm:"not null" json:"reply_id"`
	Tool               string     `gorm:"not null" json:"tool"`
	InvocationID       string     `gorm:"not null" json:"invocation_id"`
	ParentInvocationID string     `json:"parent_invocation_id,omitempty"`
	Status             string     `gorm:"not null" json:"status"`
	StartedAt          time.Time  `gorm:"not null" json:"started_at"`
	FinishedAt         *time.Time `json:"finished_at,omitempty"`
}

// ToolOutcome 保存模型后续需要的工具输出，工具审计查询始终只读取元数据。
type ToolOutcome struct {
	TraceID int64  `gorm:"primaryKey;autoIncrement:false"`
	ReplyID int64  `gorm:"not null;index"`
	Result  string `gorm:"not null"`
}

// TaskOutcome 保存子 Agent 唤醒父循环前提交的终态。
type TaskOutcome struct {
	ReplyID      int64  `gorm:"primaryKey;autoIncrement:false"`
	InvocationID string `gorm:"primaryKey"`
	TaskID       string `gorm:"not null"`
	Status       string `gorm:"not null"`
	Result       string `gorm:"not null"`
}

// TaskDispatch 保存子循环启动所需的最小信息，原参数不进入审计 API。
type TaskDispatch struct {
	ReplyID      int64  `gorm:"primaryKey;autoIncrement:false"`
	InvocationID string `gorm:"primaryKey"`
	TaskID       string `gorm:"not null"`
	ToolCallID   string `gorm:"not null"`
	Arguments    string `gorm:"not null"`
}

// TurnBudget 保存整轮共享余额，模型调用与并行工具扣款都写入同一行。
type TurnBudget struct {
	ReplyID      int64  `gorm:"primaryKey;autoIncrement:false"`
	TokensLeft   int    `gorm:"not null"`
	ToolsLeft    int    `gorm:"not null"`
	ChargedTools string `gorm:"not null"`
}

// ModelStep 保存各 Agent 最近一次完成的模型步骤，父调用标识区分并发子任务。
type ModelStep struct {
	ReplyID      int64  `gorm:"primaryKey;autoIncrement:false"`
	InvocationID string `gorm:"primaryKey"`
	Step         int    `gorm:"not null"`
	Input        string `gorm:"not null"`
	Message      string `gorm:"not null"`
	PendingTasks string `gorm:"not null;default:''"`
	CanResume    bool   `gorm:"not null;default:false"`
	TokensLeft   int    `gorm:"not null;default:-1"`
	ToolsLeft    int    `gorm:"not null;default:-1"`
}

// 回复反馈值，0 表示未反馈或撤销反馈。
const (
	FeedbackNone int16 = iota
	FeedbackHelpful
	FeedbackUnhelpful
)

// MessagePart 消息部件（辨别联合，对标 AI SDK UIMessage.parts + assistant-ui types/message.ts）。
type MessagePart struct {
	Step    int    `json:"step,omitempty"`    // 本地恢复时定位模型输出边界
	Type    string `json:"type"`              // text / reasoning / tool_call / tool_result
	Content string `json:"content,omitempty"` // 文本内容 / 工具参数 / 工具结果
	ID      string `json:"id,omitempty"`      // 工具调用 ID（tool_call/tool_result 配对）
	Label   string `json:"label,omitempty"`   // 工具名
	Status  string `json:"status,omitempty"`  // 工具调用状态：running / done / error
}

// Part 类型常量。
const (
	PartText       = "text"
	PartReasoning  = "reasoning"
	PartToolCall   = "tool_call"
	PartToolResult = "tool_result"
)
