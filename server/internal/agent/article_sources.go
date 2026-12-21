package agent

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"cognik/internal/agent/llm"
	"cognik/internal/shared/pkg/textutil"
)

const sourceSelector = `(?:来源\s*\[([1-9][0-9]*)\]|第([1-9][0-9]*)条来源)的?(?:原始)?`
const missingSource = "该文章的来源清单中没有指定的条目。"

var appendSources = regexp.MustCompile(`(?i)(?:^|[，,。！？?!；;\n])\s*(?:请|并请|并)?(?:只|仅)?(?:附上|附带|列出|给出)(?:(?:文末|文章|原文|来源|列表|中的|的)*(?:全部|所有|完整)(?:的|原始|来源|参考)*|` + sourceSelector + `)(?:网址|链接|URL)[。！!\s]*$`)
var articleSource = regexp.MustCompile(`^- \[([1-9][0-9]*)\] <(https?://[^<>\s()\\]+)>$`)

// 标题外存在时间或版本限定时，当前文章的完整来源不能自动归给指定时期。
var versionScope = regexp.MustCompile(`(?:上个?(?:月|季度|星期|版本)|上周|去年|前年|昨天|当时|以前|此前|过去|历史|原先|旧版|前一版|上一版|修订前|更新前|改版前|[0-9]{4}年|[0-9]{4}[-/][0-9]{1,2}|第[一二三四五六七八九十0-9]+版|[vV][0-9]+\.)`)
var directSource = regexp.MustCompile(`(?i)^请?(?:只要|仅要|只列出|只给出|只返回|只输出)?《([^《》\r\n]+)》的?` + sourceSelector + `(?:网址|链接|URL)[。？！?!\s]*$`)

// SourceLookupTitle 只接受单篇、单条、只要求网址的检索。
func SourceLookupTitle(query string) string {
	if match := directSource.FindStringSubmatch(query); match != nil {
		return match[1]
	}
	return ""
}

// directSourceURL 只消费本轮首查的专用回执，不把普通检索片段当成来源清单。
func directSourceURL(search, receipt *llm.Message) string {
	if search == nil || len(search.ToolCalls) != 1 || search.ToolCalls[0].Function.Name != "kb" ||
		receipt.Role != llm.Tool || receipt.ToolCallID != search.ToolCalls[0].ID {
		return ""
	}
	var p struct {
		Action string `json:"action"`
		Query  string `json:"query"`
		KBID   int64  `json:"kb_id"`
	}
	if json.Unmarshal([]byte(search.ToolCalls[0].Function.Arguments), &p) != nil || p.Action != "search" {
		return ""
	}
	if SourceLookupTitle(p.Query) == "" {
		return ""
	}
	header, answer, ok := strings.Cut(receipt.Content, "\nsource_answer: ")
	base := fmt.Sprintf("source: kb_id=%d", p.KBID)
	if header != base {
		raw, found := strings.CutPrefix(header, base+" article_id=")
		id, err := strconv.ParseInt(raw, 10, 64)
		if !found || err != nil || id <= 0 {
			return ""
		}
	}
	if !ok || strings.ContainsAny(answer, "\r\n") {
		return ""
	}
	return answer
}

// SourceLookupReceipt 按原始编号或列表位置选取，编号不一定连续。
func SourceLookupReceipt(query string, kbID, articleID int64, content string) string {
	request := directSource.FindStringSubmatch(query)
	body, refs, ok := strings.Cut(content, sourceHeading)
	if request == nil || !ok || body == "" || !validSourceList(refs) {
		return ""
	}
	prefix := fmt.Sprintf("source: kb_id=%d article_id=%d\nsource_answer: ", kbID, articleID)
	_, address := selectSource(refs, request[2], request[3])
	return prefix + address
}

// 直查只返回网址，正文附录保留原始编号。两者均从已校验的清单中选取。
func selectSource(refs, number, position string) (string, string) {
	for i, line := range strings.Split(refs, "\n") {
		source := articleSource.FindStringSubmatch(line)
		if source[1] == number || strconv.Itoa(i+1) == position {
			return line, source[2]
		}
	}
	return missingSource, missingSource
}

// articleSources 仅处理本轮首查命中完整原文、用户点名文章并要求附全部网址的情况。
// 只改发给模型的副本，工具回执、审计和断点仍保留实际来源。
func articleSources(messages []*llm.Message) ([]*llm.Message, string) {
	n := len(messages)
	if n < 4 || messages[0].Role != llm.System {
		return messages, ""
	}
	if messages[n-1].Role != llm.Tool {
		return messages, ""
	}
	user := n - 2
	for user > 0 && messages[user].Role != llm.User {
		user--
	}
	first := user + 2
	if user == 0 || first >= n {
		return messages, ""
	}
	selection := appendSources.FindStringSubmatch(messages[user].Content)
	if selection == nil {
		return messages, ""
	}
	question, call, receipt := messages[user], messages[user+1], messages[first]
	if versionScope.MatchString(namedTitle.ReplaceAllString(question.Content, "")) {
		return messages, ""
	}
	if call.Role != llm.Assistant || len(call.ToolCalls) != 1 || call.ToolCalls[0].Function.Name != "kb" ||
		receipt.Role != llm.Tool || call.ToolCalls[0].ID != receipt.ToolCallID {
		return messages, ""
	}
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(call.ToolCalls[0].Function.Arguments), &args) != nil || string(args["action"]) != `"search"` {
		return messages, ""
	}
	result, articles, suffix := sourceList(question.Content, receipt.Content, selection[1], selection[2])
	if suffix == "" {
		return messages, ""
	}
	input := slices.Clone(messages)
	if !stripRepeatedSources(input[first+1:], articles) {
		return messages, ""
	}
	system, request, search := *input[0], *question, *receipt
	system.Content += "\nThe server will append the original source lists. Answer only the requested facts from the named articles. Omit URLs and commentary about sources."
	// 清单由服务端交付，避免模型把移除网址后的副本误读为原文没有来源。
	request.Content = appendSources.ReplaceAllString(request.Content, "")
	if selection[1] != "" || selection[2] != "" {
		request.Content += "\n请在每项结论后保留原文该句的方括号引文编号。原句无编号时不要添加。另行指定的网址由系统附上，不用作结论的引文编号。"
	}
	var query string
	if json.Unmarshal(args["query"], &query) == nil && appendSources.MatchString(query) {
		args["query"], _ = json.Marshal(appendSources.ReplaceAllString(query, ""))
		raw, err := json.Marshal(args)
		if err != nil {
			return messages, ""
		}
		searchCall := *call
		searchCall.ToolCalls = slices.Clone(call.ToolCalls)
		searchCall.ToolCalls[0].Function.Arguments = string(raw)
		input[user+1] = &searchCall
	}
	search.Content = result
	input[0], input[first-2], input[first] = &system, &request, &search
	return input, suffix
}

// 并行读取也按工具调用顺序提交，逐条核对同库同文和完整来源，防止混入其他版本。
func stripRepeatedSources(rest []*llm.Message, articles map[string]citedArticle) bool {
	for len(rest) > 0 {
		calls := rest[0].ToolCalls
		if rest[0].Role != llm.Assistant || len(calls) == 0 || len(rest) <= len(calls) {
			return false
		}
		for i, call := range calls {
			read := *rest[i+1]
			var p struct {
				Action    string `json:"action"`
				KBID      int64  `json:"kb_id"`
				ArticleID int64  `json:"article_id"`
			}
			if read.Role != llm.Tool || call.ID != read.ToolCallID || call.Function.Name != "kb" ||
				json.Unmarshal([]byte(call.Function.Arguments), &p) != nil || p.Action != "get" {
				return false
			}
			entry, ok := articles[fmt.Sprintf("kb_id=%d article_id=%d", p.KBID, p.ArticleID)]
			if !ok || !strings.HasSuffix(read.Content, "\n\n"+entry.body) {
				return false
			}
			read.Content = strings.TrimSuffix(read.Content, sourceHeading+entry.refs)
			rest[i+1] = &read
		}
		rest = rest[len(calls)+1:]
	}
	return true
}

const sourceHeading = "\n\n## 来源\n"

type citedArticle struct {
	body, refs string
}

var namedTitle = regexp.MustCompile(`《([^《》\r\n]+)》`)
var fullEntry = regexp.MustCompile(`(?ms)^\[\d+\] ranking_score=[^\n]+\n    source: (kb_id=\d+ article_id=\d+)\n    # ([^\n]+)\n\n(.*?)\n    coverage=full_article$`)

// CompleteSnapshotNote 放在回执末尾，正文被裁剪时同步移除。
const CompleteSnapshotNote = "\n[index_snapshot_complete] 当前库的本次索引快照已全部返回。无需在同库重复搜索。缺证仅说明本次资料未提供。"

func fullArticles(receipt string) [][]string {
	receipt = strings.TrimSuffix(receipt, CompleteSnapshotNote)
	entries := fullEntry.FindAllStringSubmatch(receipt, -1)
	if len(entries) == 0 || !strings.HasSuffix(receipt, "\n    coverage=full_article") ||
		len(entries) != strings.Count(receipt, "\n    source: kb_id=") || len(entries) != strings.Count(receipt, "\n    coverage=") {
		return nil
	}
	return entries
}

// compactRepeatedArticles 仅精简本轮发给模型的副本。保留每次排序与评分，
// 同一来源、标题和正文只在最后一次完整回执中展开。
func compactRepeatedArticles(messages []*llm.Message) []*llm.Message {
	start := len(messages)
	for start > 0 && messages[start-1].Role != llm.User {
		start--
	}
	calls := map[string]bool{}
	for _, m := range messages[start:] {
		if m.Role != llm.Assistant {
			continue
		}
		for _, call := range m.ToolCalls {
			if call.Function.Name == "kb" && call.ID != "" {
				calls[call.ID] = true
			}
		}
	}
	if len(calls) < 2 {
		return messages
	}
	type article struct{ source, title, body string }
	seen := map[article]bool{}
	var input []*llm.Message
	for i := len(messages) - 1; i >= start; i-- {
		m := messages[i]
		if m.Role != llm.Tool || !calls[m.ToolCallID] || !strings.HasSuffix(m.Content, CompleteSnapshotNote) {
			continue
		}
		text := strings.TrimSuffix(m.Content, CompleteSnapshotNote)
		rows := fullEntry.FindAllStringSubmatchIndex(text, -1)
		if len(rows) == 0 || len(rows) != strings.Count(text, "\n    source: kb_id=") || len(rows) != strings.Count(text, "\n    coverage=") {
			continue
		}
		var out strings.Builder
		offset := 0
		for _, row := range rows {
			key := article{text[row[2]:row[3]], text[row[4]:row[5]], text[row[6]:row[7]]}
			const reference = "[正文同后文]"
			if seen[key] && len(key.body) > len(reference) {
				out.WriteString(text[offset:row[6]])
				out.WriteString(reference)
				offset = row[1]
			}
			seen[key] = true
		}
		if offset == 0 {
			continue
		}
		out.WriteString(text[offset:])
		if input == nil {
			input = slices.Clone(messages)
		}
		compact := *m
		compact.Content = out.String()
		input[i] = &compact
	}
	if input == nil {
		return messages
	}
	return input
}

// 只从标题唯一、正文完整且清单可逐项核对的文章提取来源。
func uniqueArticle(entries [][]string, title string) []string {
	var entry []string
	for _, row := range entries {
		if row[2] == title {
			if entry != nil {
				return nil
			}
			entry = row
		}
	}
	if entry == nil {
		return nil
	}
	body, refs, ok := strings.Cut(entry[3], sourceHeading)
	if !ok || body == "" || !validSourceList(refs) {
		return nil
	}
	return entry
}

// 多篇命中时只按书名号中的完整标题匹配。缺篇、重名、截断均交回常规问答。
func sourceList(question, receipt, number, position string) (string, map[string]citedArticle, string) {
	entries := fullArticles(receipt)
	var titles []string
	names := namedTitle.FindAllStringSubmatch(question, -1)
	if len(names) != strings.Count(question, "《") || len(names) != strings.Count(question, "》") {
		return "", nil, ""
	}
	for _, match := range names {
		if !slices.Contains(titles, match[1]) {
			titles = append(titles, match[1])
		}
	}
	if len(titles) == 0 && len(entries) == 1 {
		// 未加书名号的短标题必须是独立问句，避免把“查看版本说明”当成“查看版本”。
		title := entries[0][2]
		before, after, found := strings.Cut(question, title)
		const separators = " ，,。！？?!；;：:\n\t"
		if found && (before == "" || strings.TrimRight(before, separators) != before) &&
			(after == "" || strings.TrimLeft(after, separators) != after) {
			titles = append(titles, title)
		}
	}
	if len(titles) == 0 || len(titles) > len(entries) {
		return "", nil, ""
	}
	selected := make(map[string]citedArticle)
	var visible, suffix strings.Builder
	prefix, _, _ := strings.Cut(receipt, entries[0][0])
	visible.WriteString(prefix)
	if number != "" || position != "" {
		suffix.WriteString("\n\n## 指定链接")
	} else {
		suffix.WriteString("\n\n## 来源")
	}
	for _, title := range titles {
		entry := uniqueArticle(entries, title)
		if entry == nil {
			return "", nil, ""
		}
		_, refs, _ := strings.Cut(entry[3], sourceHeading)
		if _, duplicate := selected[entry[1]]; duplicate {
			return "", nil, ""
		}
		selected[entry[1]] = citedArticle{entry[3], refs}
		// 按提问顺序仅传入点名的正文，避免相似标题的费率或网址混入回答。
		visible.WriteString(strings.Replace(entry[0], sourceHeading+refs, "\n\n（来源清单由系统附在答复末尾）", 1))
		visible.WriteByte('\n')
		if len(titles) > 1 {
			fmt.Fprintf(&suffix, "\n\n### 《%s》", title)
		}
		if number != "" || position != "" {
			refs, _ = selectSource(refs, number, position)
		}
		suffix.WriteString("\n" + refs)
	}
	return strings.TrimSuffix(visible.String(), "\n"), selected, suffix.String()
}

func validSourceList(refs string) bool {
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(refs, "\n") {
		match := articleSource.FindStringSubmatch(line)
		if match == nil || seen[match[1]] || textutil.HasPrivateHint(match[2]) {
			return false
		}
		seen[match[1]] = true
		u, err := url.Parse(match[2])
		if err != nil || u.Hostname() == "" || u.User != nil {
			return false
		}
	}
	return true
}
