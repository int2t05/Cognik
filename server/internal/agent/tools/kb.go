// Package tools 提供 Agent 内置工具集。
//
// kb.go 提供已发布文章的检索、读取、浏览，以及调研草稿写入。
package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cognik/internal/agent"
	"cognik/internal/rag"
	"cognik/internal/shared/pkg/textutil"

	"cognik/internal/agent/llm"
)

// KBFilter 知识库检索/列表过滤条件（frontmatter 元数据预过滤）。
type KBFilter struct {
	Type string   // guide/reference/procedure/analysis/note/faq/snippet
	Tags []string // 多维度标签
}

// KBEntry 知识库检索结果（chunk 粒度）。
type KBEntry struct {
	FullBody bool           `json:"-"`        // 分块与已发布标题和正文完全一致，且未被裁剪
	Content  string         `json:"content"`  // chunk 正文
	Score    float64        `json:"score"`    // 相关度
	Source   string         `json:"source"`   // 文件路径（引用追踪）
	Metadata map[string]any `json:"metadata"` // frontmatter 元数据
}

// SearchOutcome 检索产出——entries + CRAG 充分性 verdict。
type SearchOutcome struct {
	EmptySnapshot    bool
	CompleteSnapshot bool        // 本次返回当前索引快照全部正文
	SourceAnswer     string      // 精确来源查询只回传请求的条目
	Entries          []KBEntry   // 检索结果（已 rerank + dedup + packing）
	Verdict          rag.Verdict // CRAG 评估：strong/ambiguous/weak
}

// KBArticle 完整文章（get 返回）。
type KBArticle struct {
	Frontmatter map[string]any `json:"frontmatter"` // frontmatter 元数据
	Content     string         `json:"content"`     // Markdown 正文
	FilePath    string         `json:"file_path"`   // 文件路径
}

// KBListItem 文章列表条目（含 article_id 供 kb(get) 调用）。
type KBListItem struct {
	ArticleID int64    `json:"article_id"`
	Slug      string   `json:"slug"`
	Title     string   `json:"title"`
	Type      string   `json:"type"`
	Tags      []string `json:"tags"`
}

// KBCreateParams 新建文章参数。
type KBCreateParams struct {
	KBID    int64
	Title   string
	Content string // Markdown 正文和引用
	Type    string // guide/reference/procedure/analysis/note/faq/snippet
	Tags    []string
}

// KBStore 提供已发布文章的检索与读取，以及待人工审核的草稿写入。
type KBStore interface {
	// Search 检索文章（BM25+pgvector→RRF→rerank→CRAG，返回 chunks + 充分性 verdict）。
	Search(ctx context.Context, query string, kbID int64, limit int, filter KBFilter) (SearchOutcome, error)
	// Get 按 article_id 读完整文章 + frontmatter。
	Get(ctx context.Context, kbID, articleID int64) (*KBArticle, error)
	// GetBatch 批量读文章摘要（每篇截断到 maxChars）。
	GetBatch(ctx context.Context, kbID int64, articleIDs []int64, maxChars int) ([]KBArticle, error)
	// List 分页列出文章标题（返回列表 + 总数）。
	List(ctx context.Context, kbID int64, filter KBFilter, limit, offset int) (items []KBListItem, total int, err error)
	// CreateDraft 保存调研草稿，由知识库管理员提交审核。
	CreateDraft(ctx context.Context, params KBCreateParams) (articleID int64, err error)
	CommittedDraftID(ctx context.Context, params KBCreateParams) (int64, error)
}

// KBTool 知识库文章工具（实现 agent.SyncTool）。
type KBTool struct {
	store       KBStore
	draftMu     sync.Mutex
	draftHour   time.Time
	draftWrites map[int64]int
}

// NewKBTool 创建知识库工具。
func NewKBTool(store KBStore) *KBTool {
	return &KBTool{store: store, draftWrites: make(map[int64]int)}
}

// Info 返回工具元信息。
func (t *KBTool) Info() *llm.ToolInfo {
	return &llm.ToolInfo{
		Name: "kb",
		Desc: `Knowledge base operations (search/get/list/create).
- search: retrieve source passages by query. Required for every verification request, including negative answers. coverage=full_article includes the entire article body. Do not fetch that article again for its text. coverage=passage may need more context. Neither label implies the entire library was searched. [sufficiency: strong|ambiguous|weak] measures relevance.
- get: read by article_id when a passage lacks context. For long articles copy next_cursor into cursor with the same IDs only if more text is needed. Batch article_ids return summaries only.
- create: save findings as a draft for human review. Include numbered citations and a Sources section with URLs in the Markdown body.
- list: paginated titles (default 20/page) — use to browse, not to answer.
- Do NOT use for: ticket status queries, user lookups, or non-KB data.`,
		ParamsOneOf: llm.NewParamsOneOfByParams(map[string]*llm.ParameterInfo{
			"action":      {Type: llm.String, Desc: "search/get/list/create", Required: true},
			"kb_id":       {Type: llm.Integer, Desc: "Target knowledge base ID", Required: true},
			"query":       {Type: llm.String, Desc: "Search query (action=search)"},
			"article_id":  {Type: llm.Integer, Desc: "Article ID (action=get)"},
			"cursor":      {Type: llm.String, Desc: "Continuation from next_cursor for a single article (action=get)"},
			"article_ids": {Type: llm.Array, Desc: "Article IDs for batch read (action=get)"},
			"title":       {Type: llm.String, Desc: "Article title (action=create)"},
			"content":     {Type: llm.String, Desc: "Markdown body (action=create)"},
			"type":        {Type: llm.String, Desc: "guide/reference/procedure/analysis/note/faq/snippet"},
			"tags":        {Type: llm.Array, Desc: "Tag list"},
			"limit":       {Type: llm.Integer, Desc: "Page size (default 20 for list, 5 for search)"},
			"offset":      {Type: llm.Integer, Desc: "Page offset (action=list, default 0)"},
		}),
	}
}

// kbParams kb 工具参数。
type kbParams struct {
	Action     string   `json:"action"`
	KBID       int64    `json:"kb_id"`
	Query      string   `json:"query,omitempty"`
	ArticleID  int64    `json:"article_id,omitempty"`
	Cursor     string   `json:"cursor,omitempty"`
	ArticleIDs []int64  `json:"article_ids,omitempty"`
	Title      string   `json:"title,omitempty"`
	Content    string   `json:"content,omitempty"`
	Type       string   `json:"type,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Limit      int      `json:"limit,omitempty"`
	Offset     int      `json:"offset,omitempty"`
}

// Call 按 action 路由到 KBStore 方法。
func (t *KBTool) Call(ctx context.Context, args string, emit agent.EventSink) (string, error) {
	var p kbParams
	if err := json.Unmarshal([]byte(args), &p); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	if p.KBID <= 0 {
		return "", fmt.Errorf("kb_id is required")
	}

	switch p.Action {
	case "search":
		return t.doSearch(ctx, p, emit)
	case "get":
		return t.doGet(ctx, p)
	case "list":
		return t.doList(ctx, p)
	case "create":
		return t.doCreate(ctx, p)
	default:
		return "", fmt.Errorf("unknown action: %s", p.Action)
	}
}

// CanRetryRead 仅放行知识库查询和读取操作。
func (t *KBTool) CanRetryRead(args string) bool {
	var p kbParams
	if json.Unmarshal([]byte(args), &p) != nil {
		return false
	}
	switch p.Action {
	case "search", "get", "list":
		return true
	default:
		return false
	}
}

func (t *KBTool) doSearch(ctx context.Context, p kbParams, emit agent.EventSink) (string, error) {
	p.Query = strings.TrimSpace(p.Query)
	if p.Query == "" {
		return "", fmt.Errorf("query is required for action=search")
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 5
	}
	outcome, err := t.store.Search(ctx, p.Query, p.KBID, limit, KBFilter{Type: p.Type, Tags: p.Tags})
	if err != nil {
		return "", fmt.Errorf("检索失败: %w", err)
	}
	entries := outcome.Entries
	if outcome.SourceAnswer != "" {
		return outcome.SourceAnswer, nil
	}
	if len(entries) == 0 || outcome.Verdict.Level == rag.VerdictWeak {
		if err := agent.RecordKnowledgeGap(ctx, p.KBID, p.Query); err != nil {
			slog.Warn("保存检索缺口失败", "kb_id", p.KBID)
		}
	}
	if len(entries) == 0 {
		if outcome.EmptySnapshot {
			return "[sufficiency: weak] 无检索结果。当前库索引没有可检索正文，本轮无需换词重查或列目录。", nil
		}
		return "[sufficiency: weak] 无检索结果", nil
	}
	var sb strings.Builder
	// 未评分不等于缺证。保留评估理由，由模型结合正文判断是否补查。
	v := outcome.Verdict
	if v.Level != "" {
		if emit != nil && v.RerankScore != nil {
			emit(agent.AgentEvent{Type: agent.EventRetrievalConfidence, RetrievalConfidence: v.RerankScore})
		}
		fmt.Fprintf(&sb, "[sufficiency: %s] %s\n\n", v.Level, v.Reason)
	}
	for i, e := range entries {
		coverage := "passage"
		if e.FullBody {
			coverage = "full_article"
		}
		// 裁剪尾部后仍能按来源续读，只有完整保留正文才看得到覆盖标记。
		fmt.Fprintf(&sb, "[%d] ranking_score=%.3f\n    source: %s\n    %s\n    coverage=%s\n", i+1, e.Score, e.Source, e.Content, coverage)
	}
	receipt := strings.TrimSpace(sb.String())
	if outcome.CompleteSnapshot {
		receipt += agent.CompleteSnapshotNote
	}
	return receipt, nil
}

func (t *KBTool) doGet(ctx context.Context, p kbParams) (string, error) {
	// 批量读取：article_ids 数组
	if len(p.ArticleIDs) > 0 {
		if p.Cursor != "" {
			return "", fmt.Errorf("cursor 仅用于单篇文章续读")
		}
		articles, err := t.store.GetBatch(ctx, p.KBID, p.ArticleIDs, 500)
		if err != nil {
			return "", fmt.Errorf("批量读取文章失败: %w", err)
		}
		if len(articles) == 0 {
			return "无文章", nil
		}
		var sb strings.Builder
		for _, a := range articles {
			fmt.Fprintf(&sb, "--- Article id=%d: %s ---\n", a.Frontmatter["article_id"], a.Frontmatter["title"])
			sb.WriteString(a.Content)
			sb.WriteString("\n\n")
		}
		return strings.TrimSpace(sb.String()), nil
	}
	// 单篇读取：article_id
	if p.ArticleID <= 0 {
		return "", fmt.Errorf("article_id or article_ids is required for action=get")
	}
	article, err := t.store.Get(ctx, p.KBID, p.ArticleID)
	if err != nil {
		return "", fmt.Errorf("读取文章失败: %w", err)
	}
	var sb strings.Builder
	if len(article.Frontmatter) > 0 {
		sb.WriteString("---\n")
		for _, k := range slices.Sorted(maps.Keys(article.Frontmatter)) {
			fmt.Fprintf(&sb, "%s: %v\n", k, article.Frontmatter[k])
		}
		sb.WriteString("---\n\n")
	}
	sb.WriteString(article.Content)
	return articlePage(p, sb.String())
}

// articlePage 每次重新读取可见正文，以内容指纹阻止跨库、跨文章或跨版本拼接。
func articlePage(p kbParams, text string) (string, error) {
	if p.Cursor == "" && len(text) <= agent.ToolResultBytes {
		return text, nil
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "%d/%d/", p.KBID, p.ArticleID)
	hash.Write([]byte(text))
	version := fmt.Sprintf("%x", hash.Sum(nil)[:10])
	start := 0
	if p.Cursor != "" {
		key, offset, _ := strings.Cut(p.Cursor, ".")
		n, err := strconv.Atoi(offset)
		if err != nil || key != version || n <= 0 || n >= len(text) || !utf8.RuneStart(text[n]) {
			return "", fmt.Errorf("续读位置无效或文章已更新，请重新检索并从头读取")
		}
		start = n
	}
	// 预留首行游标空间，正文保持 UTF-8 边界。
	page := textutil.PrefixBytes(text[start:], agent.ToolResultBytes-64)
	if end := start + len(page); end < len(text) {
		return fmt.Sprintf("next_cursor=%s.%d\n%s", version, end, page), nil
	}
	return "next_cursor=end\n" + page, nil
}

func (t *KBTool) doList(ctx context.Context, p kbParams) (string, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 20
	}
	offset := p.Offset
	if offset < 0 {
		offset = 0
	}
	items, total, err := t.store.List(ctx, p.KBID, KBFilter{Type: p.Type, Tags: p.Tags}, limit, offset)
	if err != nil {
		return "", fmt.Errorf("列出文章失败: %w", err)
	}
	if len(items) == 0 {
		return "无文章", nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "共 %d 篇，显示 %d-%d：\n", total, offset+1, offset+len(items))
	for i, item := range items {
		fmt.Fprintf(&sb, "[%d] id=%d %s (%s) slug=%s\n", offset+i+1, item.ArticleID, item.Title, item.Type, item.Slug)
	}
	return strings.TrimSpace(sb.String()), nil
}

func (t *KBTool) doCreate(ctx context.Context, p kbParams) (string, error) {
	if strings.TrimSpace(p.Title) == "" {
		return "", fmt.Errorf("title is required for action=create")
	}
	if strings.TrimSpace(p.Content) == "" {
		return "", fmt.Errorf("content is required for action=create")
	}
	if p.Type == "" {
		return "", fmt.Errorf("type is required for action=create")
	}
	if !t.reserveDraft(agent.UserIDFromCtx(ctx), time.Now()) {
		return "", fmt.Errorf("调研草稿写入次数已达每小时上限")
	}
	id, err := t.store.CreateDraft(ctx, p.draftParams())
	if err != nil {
		return "", fmt.Errorf("保存草稿失败: %w", err)
	}
	return savedDraftResult(id), nil
}

// ReadCommittedResult 仅读取原提交凭证，不占用草稿写入次数。
func (t *KBTool) ReadCommittedResult(ctx context.Context, args string) (string, bool, error) {
	var p kbParams
	if json.Unmarshal([]byte(args), &p) != nil || p.Action != "create" {
		return "", false, nil
	}
	id, err := t.store.CommittedDraftID(ctx, p.draftParams())
	if err != nil || id == 0 {
		return "", false, err
	}
	return savedDraftResult(id), true, nil
}

func (p kbParams) draftParams() KBCreateParams {
	return KBCreateParams{
		KBID:    p.KBID,
		Title:   p.Title,
		Content: p.Content,
		Type:    p.Type,
		Tags:    p.Tags,
	}
}

func savedDraftResult(id int64) string {
	return fmt.Sprintf("文章已保存为草稿（article_id: %d），等待人工审核和发布", id)
}

// reserveDraft 限制单账户在本进程的草稿写入尝试，失败请求同样占用额度。
func (t *KBTool) reserveDraft(userID int64, now time.Time) bool {
	const maxDraftWritesPerHour = 10
	hour := now.Truncate(time.Hour)
	t.draftMu.Lock()
	defer t.draftMu.Unlock()
	if !t.draftHour.Equal(hour) {
		clear(t.draftWrites)
		t.draftHour = hour
	}
	if t.draftWrites[userID] >= maxDraftWritesPerHour {
		return false
	}
	t.draftWrites[userID]++
	return true
}
