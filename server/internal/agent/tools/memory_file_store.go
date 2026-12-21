// Package tools 提供 Agent 内置工具集。
//
// memory_file_store.go：MemoryStore 文件式实现——记忆以 md 文件存储，MEMORY.md 作索引。
// 门户记忆存于账户目录下，session 按会话隔离，global 按账户跨会话共享。
// 参考 Claude Code ~/.claude/memories/：可检查、可编辑、无数据库。
package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cognik/internal/agent"

	"github.com/gofrs/flock"
)

// FileMemoryStore 记忆文件式存储。
type FileMemoryStore struct {
	mu          sync.RWMutex
	storageRoot string // 存储根目录（如 "storage/"）
	maxLines    int    // MEMORY.md 最大行数
}

// NewFileMemoryStore 创建文件式记忆存储。
func NewFileMemoryStore(storageRoot string, maxLines int) *FileMemoryStore {
	if maxLines <= 0 {
		maxLines = 200
	}
	return &FileMemoryStore{storageRoot: storageRoot, maxLines: maxLines}
}

var memoryKeyPattern = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}_-]{0,79}$`)

func validMemoryKey(key string) bool {
	return memoryKeyPattern.MatchString(key) && !strings.EqualFold(key, "memory") && filepath.IsLocal(key+".md")
}

// memoryDir 按认证账户和会话确定记忆目录。
func (s *FileMemoryStore) memoryDir(ctx context.Context, scope, sessionID string) string {
	root := s.storageRoot
	if userID := agent.UserIDFromCtx(ctx); userID > 0 {
		root = agent.AccountMemoryRoot(root, userID)
	}
	if scope == "session" {
		if sessionID == "" {
			sessionID = "default"
		}
		return filepath.Join(root, "sessions", sessionID)
	}
	return filepath.Join(root, "global")
}

const memoryReceiptField = "operation_receipts"

// Remember 保存记忆正文，调用凭证与正文同时替换。
func (s *FileMemoryStore) Remember(ctx context.Context, text, scope, key string, importance int, sessionID string) (string, error) {
	err := s.changeMemory(ctx, scope, key, sessionID, true, func(fields map[string]string, _ string) (string, error) {
		now := time.Now().Format(time.RFC3339)
		fields["name"] = key
		fields["description"] = memoryDescription(text)
		fields["created"] = now
		fields["modified"] = now
		fields["importance"] = fmt.Sprint(importance)
		fields["status"] = "active"
		return text, nil
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// changeMemory 在锁内读写同一文档。索引可以用已提交的记忆重建。
func (s *FileMemoryStore) changeMemory(ctx context.Context, scope, key, sessionID string, create bool, change func(map[string]string, string) (string, error)) error {
	if !validMemoryKey(key) {
		return fmt.Errorf("记忆名称无效")
	}
	dir := s.memoryDir(ctx, scope, sessionID)
	if scope != "session" && strings.EqualFold(key, agent.AccountReviewKey) {
		if create {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return fmt.Errorf("创建复盘目录失败: %w", err)
			}
		}
		// 摘要及游标的读、版本比较与替换共享同一跨实例锁。
		lock := flock.New(filepath.Join(dir, agent.AccountReviewKey+".lock"), flock.SetFlag(os.O_CREATE|os.O_RDWR))
		defer lock.Close()
		locked, err := lock.TryLockContext(ctx, 20*time.Millisecond)
		if err != nil {
			return fmt.Errorf("锁定账户复盘失败: %w", err)
		}
		if !locked {
			return errors.New("无法锁定账户复盘")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	file := filepath.Join(dir, key+".md")
	data, err := os.ReadFile(file)
	if err != nil {
		if !create || !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("读取记忆失败: %w", err)
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("创建记忆目录失败: %w", err)
		}
	}
	fields, body := parseFrontmatter(string(data))
	receipt := agent.ToolInvocationID(ctx)
	if hasMemoryReceipt(fields, receipt) {
		return s.rebuildMemoryIndex(dir)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	body, err = change(fields, body)
	if err != nil {
		return err
	}
	if receipt != "" {
		fields[memoryReceiptField] = strings.Trim(fields[memoryReceiptField]+","+receipt, ",")
	}
	if err := writeMemoryFile(file, []byte(renderFrontmatter(fields)+"\n"+body+"\n")); err != nil {
		return fmt.Errorf("写入记忆失败: %w", err)
	}
	return s.rebuildMemoryIndex(dir)
}

func hasMemoryReceipt(fields map[string]string, receipt string) bool {
	return receipt != "" && strings.Contains(","+fields[memoryReceiptField]+",", ","+receipt+",")
}

// HasCommittedWrite 读取原账号和会话中的写入凭证，无需改动正文和目录。
func (s *FileMemoryStore) HasCommittedWrite(ctx context.Context, scope, key, sessionID string) (bool, error) {
	file, receipt := s.memoryReceiptTarget(ctx, scope, key, sessionID)
	if file == "" {
		return false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return readMemoryReceipt(file, receipt)
}

// RecoverCommittedWrite 确认已持久化的记忆，并在同一把锁内补齐可重建索引。
func (s *FileMemoryStore) RecoverCommittedWrite(ctx context.Context, scope, key, sessionID string) (bool, error) {
	file, receipt := s.memoryReceiptTarget(ctx, scope, key, sessionID)
	if file == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	found, err := readMemoryReceipt(file, receipt)
	if err != nil || !found {
		return false, err
	}
	return true, s.rebuildMemoryIndex(filepath.Dir(file))
}

func (s *FileMemoryStore) memoryReceiptTarget(ctx context.Context, scope, key, sessionID string) (string, string) {
	receipt := agent.ToolInvocationID(ctx)
	if !validMemoryKey(key) || receipt == "" || (scope != "session" && scope != "global") {
		return "", ""
	}
	return filepath.Join(s.memoryDir(ctx, scope, sessionID), key+".md"), receipt
}

func readMemoryReceipt(file, receipt string) (bool, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	fields, _ := parseFrontmatter(string(data))
	return hasMemoryReceipt(fields, receipt), nil
}

func memoryDescription(text string) string {
	return truncateString(strings.Join(strings.Fields(text), " "), 60)
}

// 汉字和数字不会在大小写转换时变化，可先在原始文件中排除不匹配的条目。
var memoryLiteral = regexp.MustCompile(`[\p{Han}0-9][\p{Han}0-9 ]*`)

type memoryQuery struct {
	lower                     string
	alternate                 string
	literal, alternateLiteral []byte
}

func requiredMemoryLiteral(query string) []byte {
	var longest string
	for _, part := range memoryLiteral.FindAllString(query, -1) {
		if len(part) > len(longest) {
			longest = part
		}
	}
	return []byte(longest)
}

// Recall 按正文、描述和文件名的优先级检索记忆。
func (s *FileMemoryStore) Recall(ctx context.Context, query, scope string, limit int, sessionID string) ([]MemoryEntry, error) {
	return s.RecallEither(ctx, query, "", scope, limit, sessionID)
}

// RecallEither 在同一轮读取中核对原词和同义词，每份记忆只返回一次。
func (s *FileMemoryStore) RecallEither(ctx context.Context, query, synonym, scope string, limit int, sessionID string) ([]MemoryEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 5
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	dir := s.memoryDir(ctx, scope, sessionID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	match := memoryQuery{lower: strings.ToLower(query), literal: requiredMemoryLiteral(query)}
	if synonym != "" {
		match.alternate = strings.ToLower(synonym)
		match.alternateLiteral = requiredMemoryLiteral(synonym)
	}
	// 同字段内原词优先。只有原词正文填满才可提前停止。
	var bodyHits, alternateBodies, descriptionHits, alternateDescriptions []MemoryEntry
	collect := func(hit memoryMatch) bool {
		var bucket *[]MemoryEntry
		switch {
		case hit.Score == 1 && !hit.alternate:
			bucket = &bodyHits
		case hit.Score == 1:
			bucket = &alternateBodies
		case hit.Score == 0.5 && !hit.alternate:
			bucket = &descriptionHits
		case hit.Score == 0.5:
			bucket = &alternateDescriptions
		default:
			return false
		}
		if len(*bucket) < limit {
			*bucket = append(*bucket, hit.MemoryEntry)
		}
		return len(bodyHits) == limit
	}

	// 文件名前部命中已足够时，逐条读取并提前退出。
	head := min(8, len(entries))
	for _, entry := range entries[:head] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if collect(matchMemoryFile(dir, entry, match)) {
			break
		}
	}
	for tail := entries[head:]; len(tail) > 0 && len(bodyHits) < limit; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		size := min(32, len(tail))
		for _, hit := range matchMemoryBatch(ctx, dir, tail[:size], match) {
			if collect(hit) {
				break
			}
		}
		tail = tail[size:]
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, rest := range [][]MemoryEntry{alternateBodies, descriptionHits, alternateDescriptions} {
		bodyHits = append(bodyHits, rest[:min(len(rest), limit-len(bodyHits))]...)
	}
	return bodyHits, nil
}

// matchMemoryBatch 限制同时读取的文件数，按原顺序返回匹配项。
func matchMemoryBatch(ctx context.Context, dir string, entries []os.DirEntry, query memoryQuery) []memoryMatch {
	results := make([]memoryMatch, len(entries))
	const parallel = 8
	var workers sync.WaitGroup
	for worker := range min(parallel, len(entries)) {
		workers.Go(func() {
			for i := worker; i < len(entries) && ctx.Err() == nil; i += parallel {
				results[i] = matchMemoryFile(dir, entries[i], query)
			}
		})
	}
	workers.Wait()
	return results
}

type memoryMatch struct {
	MemoryEntry
	alternate bool
}

// matchMemoryFile 从本次读取的正文与描述确认命中。
func matchMemoryFile(dir string, entry os.DirEntry, query memoryQuery) memoryMatch {
	if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") || entry.Name() == "MEMORY.md" {
		return memoryMatch{}
	}
	path := filepath.Join(dir, entry.Name())
	data, err := os.ReadFile(path)
	if err != nil {
		return memoryMatch{}
	}
	// 空的必需片段不能排除候选，仍需执行大小写无关的匹配。
	if !bytes.Contains(data, query.literal) && (query.alternate == "" || !bytes.Contains(data, query.alternateLiteral)) {
		return memoryMatch{}
	}
	fields, body := parseFrontmatter(string(data))
	if fields["status"] == "disabled" {
		return memoryMatch{}
	}
	for i, text := range []string{body, fields["description"]} {
		lower := strings.ToLower(text)
		alternate := !strings.Contains(lower, query.lower)
		if alternate && (query.alternate == "" || !strings.Contains(lower, query.alternate)) {
			continue
		}
		score := 1.0
		if i == 1 {
			score = 0.5
		}
		return memoryMatch{MemoryEntry: MemoryEntry{Content: body, Score: score, Source: path, Metadata: fmToAny(fields)}, alternate: alternate}
	}
	return memoryMatch{}
}

// Forget 将状态写入元数据，保留正文和已经提交的凭证。
func (s *FileMemoryStore) Forget(ctx context.Context, scope, key string, sessionID string) error {
	return s.changeMemory(ctx, scope, key, sessionID, false, func(fields map[string]string, body string) (string, error) {
		fields["status"] = "disabled"
		return body, nil
	})
}

// Update 更新已有记忆的正文和描述。
func (s *FileMemoryStore) Update(ctx context.Context, scope, key, text string, sessionID string) error {
	return s.changeMemory(ctx, scope, key, sessionID, false, func(fields map[string]string, _ string) (string, error) {
		fields["modified"] = time.Now().Format(time.RFC3339)
		fields["description"] = memoryDescription(text)
		return text, nil
	})
}

// ReadAccountReview 读取同一文件中的复盘正文与增量游标。
func (s *FileMemoryStore) ReadAccountReview(ctx context.Context) (agent.ReviewCheckpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	path := filepath.Join(s.memoryDir(ctx, "global", ""), agent.AccountReviewKey+".md")
	data, info, err := readMemorySnapshot(path, time.Time{})
	if errors.Is(err, os.ErrNotExist) {
		return agent.ReviewCheckpoint{}, nil
	}
	if err != nil {
		return agent.ReviewCheckpoint{}, err
	}
	fields, body := parseFrontmatter(string(data))
	state, err := parseReviewCheckpoint(fields, body)
	if err == nil && state.ReviewedAt.IsZero() {
		// 旧摘要没有游标。保留已有摘要与复盘间隔，从有效记忆重新建立游标。
		state.ReviewedAt = info.ModTime()
	}
	return state, err
}

// SaveAccountReview 原子提交摘要和游标，并保护生成期间被修改的旧摘要。
func (s *FileMemoryStore) SaveAccountReview(ctx context.Context, previous, next agent.ReviewCheckpoint) error {
	key := agent.AccountReviewKey
	return s.changeMemory(ctx, "global", key, "", true, func(fields map[string]string, body string) (string, error) {
		current, err := parseReviewCheckpoint(fields, body)
		if err != nil {
			return "", err
		}
		if current.Summary != previous.Summary || current.EntryKey != previous.EntryKey ||
			!current.EntryUpdatedAt.Equal(previous.EntryUpdatedAt) ||
			(!current.ReviewedAt.IsZero() && !current.ReviewedAt.Equal(previous.ReviewedAt)) {
			return "", errors.New("复盘正文或游标已变更")
		}
		now := next.ReviewedAt.Format(time.RFC3339Nano)
		fields["name"] = key
		fields["description"] = memoryDescription(next.Summary)
		if fields["created"] == "" {
			fields["created"] = now
		}
		fields["modified"] = now
		fields["importance"] = "5"
		fields["status"] = "active"
		fields["reviewed_at"] = now
		fields["review_cursor_time"] = next.EntryUpdatedAt.Format(time.RFC3339Nano)
		fields["review_cursor_key"] = next.EntryKey
		fields["review_has_backlog"] = strconv.FormatBool(next.HasBacklog)
		return next.Summary, nil
	})
}

// parseReviewCheckpoint 旧文件只包含正文，没有可推进的来源进度。
func parseReviewCheckpoint(fields map[string]string, body string) (agent.ReviewCheckpoint, error) {
	state := agent.ReviewCheckpoint{Summary: body}
	if fields["reviewed_at"] == "" {
		return state, nil
	}
	reviewed, reviewErr := time.Parse(time.RFC3339Nano, fields["reviewed_at"])
	cursor, cursorErr := time.Parse(time.RFC3339Nano, fields["review_cursor_time"])
	backlog, backlogErr := strconv.ParseBool(fields["review_has_backlog"])
	if errors.Join(reviewErr, cursorErr, backlogErr) != nil || fields["review_cursor_key"] == "" {
		return agent.ReviewCheckpoint{}, errors.New("复盘游标格式无效")
	}
	state.ReviewedAt, state.EntryUpdatedAt = reviewed, cursor
	state.EntryKey, state.HasBacklog = fields["review_cursor_key"], backlog
	return state, nil
}

// readMemorySnapshot 通过同一个文件句柄取得正文和修改时间，旧文件无需读取正文。
func readMemorySnapshot(path string, since time.Time) ([]byte, os.FileInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if info.ModTime().Before(since) {
		return nil, nil, nil
	}
	body, err := io.ReadAll(file)
	return body, info, err
}

// List 从已提交的记忆生成列表，目录索引缺失时仍可列出内容。
func (s *FileMemoryStore) List(ctx context.Context, scope string, sessionID string) ([]MemoryListItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeMemoryIndex(s.memoryDir(ctx, scope, sessionID))
}

// ListSessionEntries 列出会话记忆条目（含正文，供 SessionExtractor 提取用）。
// 实现 agent.SessionMemoryStore 接口。
func (s *FileMemoryStore) ListSessionEntries(ctx context.Context, sessionID string) ([]agent.SessionMemoryEntry, error) {
	return s.ListSessionEntriesSince(ctx, sessionID, time.Time{})
}

// ListSessionEntriesSince 读取游标时间及之后的有效记忆，保留同一时间戳的候选。
func (s *FileMemoryStore) ListSessionEntriesSince(ctx context.Context, sessionID string, since time.Time) ([]agent.SessionMemoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	dir := s.memoryDir(ctx, "session", sessionID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var result []agent.SessionMemoryEntry
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") || e.Name() == "MEMORY.md" {
			continue
		}
		data, info, err := readMemorySnapshot(filepath.Join(dir, e.Name()), since)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info == nil {
			continue
		}
		meta, body := parseFrontmatter(string(data))
		if meta["status"] == "disabled" {
			continue
		}
		key := strings.TrimSuffix(e.Name(), ".md")
		result = append(result, agent.SessionMemoryEntry{Key: key, Content: body, ModifiedAt: info.ModTime()})
	}
	return result, nil
}

// activeMemoryIndex 以文件名顺序返回有效条目，并限制可见列表大小。
func (s *FileMemoryStore) activeMemoryIndex(dir string) ([]MemoryListItem, error) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	limit := max(s.maxLines-2, 0)
	items := make([]MemoryListItem, 0, min(len(files), limit))
	for _, entry := range files {
		if len(items) >= limit {
			break
		}
		key := strings.TrimSuffix(entry.Name(), ".md")
		if entry.IsDir() || key == entry.Name() || !validMemoryKey(key) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		fields, _ := parseFrontmatter(string(data))
		if fields["status"] == "disabled" {
			continue
		}
		items = append(items, MemoryListItem{Key: key, Description: fields["description"]})
	}
	return items, nil
}

func (s *FileMemoryStore) rebuildMemoryIndex(dir string) error {
	items, err := s.activeMemoryIndex(dir)
	if err != nil {
		return err
	}
	var content strings.Builder
	content.WriteString("# Memory Index\n\n")
	for _, item := range items {
		fmt.Fprintf(&content, "- [%s](%s.md) — %s\n", item.Key, item.Key, item.Description)
	}
	return writeMemoryFile(filepath.Join(dir, "MEMORY.md"), []byte(content.String()))
}

// writeMemoryFile 原子替换文件，使读取始终看到完整文档。
func writeMemoryFile(file string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(file), ".memory-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	if writeErr == nil {
		writeErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

// parseFrontmatter 解析 --- 分隔的 frontmatter，返回 map + 正文。
func parseFrontmatter(content string) (map[string]string, string) {
	fm := make(map[string]string)
	if !strings.HasPrefix(content, "---\n") {
		return fm, content
	}
	parts := strings.SplitN(content[4:], "\n---\n", 2)
	if len(parts) != 2 {
		return fm, content
	}
	for _, line := range strings.Split(parts[0], "\n") {
		if idx := strings.Index(line, ":"); idx > 0 {
			fm[strings.TrimSpace(line[:idx])] = strings.TrimSpace(line[idx+1:])
		}
	}
	return fm, strings.TrimSpace(parts[1])
}

// renderFrontmatter 渲染 map 为 frontmatter 字符串。
func renderFrontmatter(fm map[string]string) string {
	var sb strings.Builder
	sb.WriteString("---\n")
	keys := make([]string, 0, len(fm))
	for key := range fm {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(&sb, "%s: %s\n", key, fm[key])
	}
	sb.WriteString("---")
	return sb.String()
}

// truncateString 截断字符串到 maxLen 字符（rune 计数）。
func truncateString(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

// fmToAny 将 map[string]string 转为 map[string]any。
func fmToAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k != memoryReceiptField {
			out[k] = v
		}
	}
	return out
}
