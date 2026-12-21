// Package tools 提供 Agent 内置工具集。
//
// memory.go：记忆工具（SyncTool）。action 参数区分 5 操作：
// remember/recall/forget/update/list。scope 区分 session（会话级）/global（跨会话）。
package tools

import (
	"cognik/internal/shared/pkg/identity"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"cognik/internal/agent"

	"cognik/internal/agent/llm"
)

// MemoryEntry 记忆检索结果。
type MemoryEntry struct {
	Content  string         `json:"content"`  // 记忆正文
	Score    float64        `json:"score"`    // 相关度
	Source   string         `json:"source"`   // 文件路径
	Metadata map[string]any `json:"metadata"` // frontmatter 元数据
}

// MemoryListItem 记忆列表条目（不返回全文）。
type MemoryListItem struct {
	Key         string `json:"key"`
	Description string `json:"description"`
}

// MemoryStore 记忆存储抽象（session/global 文件式）。
type MemoryStore interface {
	// Remember 写入记忆到 session 或 global。
	Remember(ctx context.Context, text, scope, key string, importance int, sessionID string) (string, error)
	// Recall 检索记忆（正文和描述子串匹配）。
	Recall(ctx context.Context, query, scope string, limit int, sessionID string) ([]MemoryEntry, error)
	// Forget 标记失效（frontmatter status: disabled）。
	Forget(ctx context.Context, scope, key string, sessionID string) error
	// Update 更新已有记忆（同 key 覆盖）。
	Update(ctx context.Context, scope, key, text string, sessionID string) error
	// List 列出某 scope 所有记忆条目（读 MEMORY.md）。
	List(ctx context.Context, scope string, sessionID string) ([]MemoryListItem, error)
	HasCommittedWrite(ctx context.Context, scope, key, sessionID string) (bool, error)
}

// MemoryTool 记忆工具（实现 agent.SyncTool）。
type MemoryTool struct {
	store MemoryStore
}

// NewMemoryTool 创建记忆工具。
func NewMemoryTool(store MemoryStore) *MemoryTool {
	return &MemoryTool{store: store}
}

// Info 返回工具元信息。
func (t *MemoryTool) Info() *llm.ToolInfo {
	return &llm.ToolInfo{
		Name: "memory",
		Desc: `Agent memory operations (remember/recall/forget/update/list) with session/global scope.
- recall: use for personal context and past decisions. Match the exact entity, never substitute a similar name. If wording may differ, try a short synonym. For current KB facts, search the KB directly.
- remember/update/forget: act only on the current user turn. Never repeat or acknowledge a past memory request. Save only durable decisions and preferences.
- Do NOT use for: data already in the KB, or one-off conversation details.`,
		ParamsOneOf: llm.NewParamsOneOfByParams(map[string]*llm.ParameterInfo{
			"action":     {Type: llm.String, Desc: "remember/recall/forget/update/list", Required: true},
			"scope":      {Type: llm.String, Desc: "session / global", Required: true},
			"text":       {Type: llm.String, Desc: "Memory text (action=remember/update)"},
			"synonym":    {Type: llm.String, Desc: "For unnamed topics include a short equivalent noun only, without the requested attribute. Never change a named entity or number."},
			"query":      {Type: llm.String, Desc: "One short literal substring, preferably the exact entity name. Never combine keywords or add question words."},
			"key":        {Type: llm.String, Desc: "Memory key (action=forget/update)"},
			"importance": {Type: llm.Integer, Desc: "1-10 (action=remember)"},
			"limit":      {Type: llm.Integer, Desc: "Max results (default 5, action=recall)"},
		}),
	}
}

// memoryParams memory 工具参数。
type memoryParams struct {
	Action     string `json:"action"`
	Scope      string `json:"scope"`
	Text       string `json:"text,omitempty"`
	Synonym    string `json:"synonym,omitempty"`
	Query      string `json:"query,omitempty"`
	Key        string `json:"key,omitempty"`
	Importance int    `json:"importance,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

// Call 按 action 路由到 MemoryStore 方法。
func (t *MemoryTool) Call(ctx context.Context, args string, emit agent.EventSink) (string, error) {
	var p memoryParams
	if err := json.Unmarshal([]byte(args), &p); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	if p.Scope != "session" && p.Scope != "global" {
		return "", fmt.Errorf("scope must be session or global")
	}

	if id, _ := identity.Library(ctx); id > 0 && p.Scope != "session" {
		return "", fmt.Errorf("受限会话仅允许会话内记忆")
	}
	switch p.Action {
	case "remember":
		return t.doRemember(ctx, p)
	case "recall":
		return t.doRecall(ctx, p)
	case "forget":
		return t.doForget(ctx, p)
	case "update":
		return t.doUpdate(ctx, p)
	case "list":
		return t.doList(ctx, p)
	default:
		return "", fmt.Errorf("unknown action: %s", p.Action)
	}
}

// CanRetryRead 仅放行记忆查询和列表操作。
func (t *MemoryTool) CanRetryRead(args string) bool {
	var p memoryParams
	return json.Unmarshal([]byte(args), &p) == nil && (p.Action == "recall" || p.Action == "list")
}

func (t *MemoryTool) doRemember(ctx context.Context, p memoryParams) (string, error) {
	if strings.TrimSpace(p.Text) == "" {
		return "", fmt.Errorf("text is required for action=remember")
	}
	if p.Key == "" {
		return "", fmt.Errorf("key is required for action=remember")
	}
	key, err := t.store.Remember(ctx, p.Text, p.Scope, p.Key, p.Importance, agent.SessionIDFromCtx(ctx))
	if err != nil {
		return "", fmt.Errorf("写入记忆失败: %w", err)
	}
	p.Key = key
	return memoryWriteResult("写入", p), nil
}

func (t *MemoryTool) doRecall(ctx context.Context, p memoryParams) (string, error) {
	query := strings.TrimSpace(p.Query)
	if query == "" {
		return "无相关记忆", nil
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 5
	}
	sessionID := agent.SessionIDFromCtx(ctx)
	var entries []MemoryEntry
	var err error
	synonym := strings.TrimSpace(p.Synonym)
	// 模型有时把所问属性一起写进同义词。保留原查询，只在主题足够长时去掉属性。
	for _, suffix := range []string{"时间", "日期", "地点", "时长", "期限"} {
		if topic, ok := strings.CutSuffix(synonym, suffix); ok && len([]rune(strings.TrimSpace(topic))) >= 2 {
			synonym = strings.TrimSpace(topic)
			break
		}
	}
	if store, ok := t.store.(interface {
		RecallEither(context.Context, string, string, string, int, string) ([]MemoryEntry, error)
	}); ok && synonym != "" && !strings.EqualFold(query, synonym) {
		entries, err = store.RecallEither(ctx, query, synonym, p.Scope, limit, sessionID)
	} else {
		entries, err = t.store.Recall(ctx, query, p.Scope, limit, sessionID)
	}
	if err != nil {
		return "", fmt.Errorf("检索记忆失败: %w", err)
	}
	if len(entries) == 0 {
		return "无相关记忆", nil
	}
	var sb strings.Builder
	// 模型和门户仅需文件名定位记忆，不应收到服务器目录。
	for i, e := range entries {
		fmt.Fprintf(&sb, "[%d] score=%.3f %s\n    %s\n", i+1, e.Score, filepath.Base(e.Source), e.Content)
	}
	return strings.TrimSpace(sb.String()), nil
}

func (t *MemoryTool) doForget(ctx context.Context, p memoryParams) (string, error) {
	if p.Key == "" {
		return "", fmt.Errorf("key is required for action=forget")
	}
	if err := t.store.Forget(ctx, p.Scope, p.Key, agent.SessionIDFromCtx(ctx)); err != nil {
		return "", fmt.Errorf("标记失效失败: %w", err)
	}
	return memoryWriteResult("标记失效", p), nil
}

func (t *MemoryTool) doUpdate(ctx context.Context, p memoryParams) (string, error) {
	if p.Key == "" {
		return "", fmt.Errorf("key is required for action=update")
	}
	if strings.TrimSpace(p.Text) == "" {
		return "", fmt.Errorf("text is required for action=update")
	}
	if err := t.store.Update(ctx, p.Scope, p.Key, p.Text, agent.SessionIDFromCtx(ctx)); err != nil {
		return "", fmt.Errorf("更新记忆失败: %w", err)
	}
	return memoryWriteResult("更新", p), nil
}

// ReadCommittedResult 核对记忆文件中与修改同时提交的原调用凭证。
func (t *MemoryTool) ReadCommittedResult(ctx context.Context, args string) (string, bool, error) {
	var p memoryParams
	if json.Unmarshal([]byte(args), &p) != nil {
		return "", false, nil
	}
	var action string
	switch p.Action {
	case "remember":
		action = "写入"
	case "forget":
		action = "标记失效"
	case "update":
		action = "更新"
	default:
		return "", false, nil
	}
	found, err := t.store.HasCommittedWrite(ctx, p.Scope, p.Key, agent.SessionIDFromCtx(ctx))
	if err != nil || !found {
		return "", false, err
	}
	return memoryWriteResult(action, p), true, nil
}

func memoryWriteResult(action string, p memoryParams) string {
	return fmt.Sprintf("记忆已%s（scope=%s, key=%s）", action, p.Scope, p.Key)
}

func (t *MemoryTool) doList(ctx context.Context, p memoryParams) (string, error) {
	items, err := t.store.List(ctx, p.Scope, agent.SessionIDFromCtx(ctx))
	if err != nil {
		return "", fmt.Errorf("列出记忆失败: %w", err)
	}
	if len(items) == 0 {
		return "无记忆条目", nil
	}
	var sb strings.Builder
	for i, item := range items {
		fmt.Fprintf(&sb, "[%d] %s — %s\n", i+1, item.Key, item.Description)
	}
	return strings.TrimSpace(sb.String()), nil
}
