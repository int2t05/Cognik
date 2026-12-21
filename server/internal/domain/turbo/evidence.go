// 长网页取证只截取一段连续原文，避免拼接造成错误引用。
package turbo

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	evidenceLimit  = 4800
	evidenceStride = 400
)

// evidenceTerms 保留数字、版本和标识符，中文按相邻双字匹配。
func evidenceTerms(text string, visit func(string)) {
	for word := range strings.FieldsFuncSeq(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '.' && r != '_'
	}) {
		word = strings.Trim(word, ".")
		start, previous := 0, -1
		for i, r := range word {
			if unicode.Is(unicode.Han, r) {
				end := i + utf8.RuneLen(r)
				if i-start >= 2 {
					visit(word[start:i])
				}
				if previous >= 0 {
					visit(word[previous:end])
				}
				previous, start = i, end
			} else {
				previous = -1
			}
		}
		if len(word)-start >= 2 {
			visit(word[start:])
		}
	}
}

func addEvidenceTerms(terms map[string]int, query string) {
	evidenceTerms(strings.ToLower(query), func(term string) {
		terms[term] = 1
		if strings.ContainsAny(term, "0123456789_") {
			terms[term] = 3
		}
	})
}

// 分词会丢掉连字符和单字母选项，保留命令与选项以区分参数示例和普通词。
var commandOption = regexp.MustCompile(`[a-zA-Z0-9_.-]+ --?[a-zA-Z][a-zA-Z0-9-]*`)

// evidenceWindow 在重叠小窗口中优先选择涵盖多个检索词的区域。
// 同一词重复出现时限制加分，避免目录和页眉压过正文。
func evidenceWindow(body, query, locator string) (string, int) {
	// 保留原文坐标，表格和锚点均按原始字符偏移定位。
	if len(body) <= evidenceLimit {
		return body, 0
	}
	text := []rune(body)
	if len(text) <= evidenceLimit {
		return body, 0
	}
	terms := map[string]int{}
	addEvidenceTerms(terms, query)
	commands := commandOption.FindAllString(query, 4)
	best, start := 0, 0
	counts := make(map[string]int)
	for i := 0; i < len(text) && len(terms) > 0; i += evidenceStride {
		clear(counts)
		score := 0
		end := min(i+2*evidenceStride, len(text))
		window := string(text[i:end])
		if len(commands) > 0 && strings.Contains(window, " -") {
			// 跳过可能被窗口边界截断的参数，相邻重叠窗口会覆盖完整命令。
			found := make(map[string]bool)
			for _, pos := range commandOption.FindAllStringIndex(window, -1) {
				if (pos[0] == 0 && i > 0) || (pos[1] == len(window) && end < len(text)) {
					continue
				}
				found[window[pos[0]:pos[1]]] = true
			}
			for _, command := range commands {
				if found[command] {
					score += 12
				}
			}
		}
		evidenceTerms(strings.ToLower(window), func(term string) {
			if weight := terms[term]; weight > 0 {
				if counts[term] == 0 {
					score += 4 * weight
				} else if counts[term] < 3 {
					score += weight
				}
				counts[term]++
			}
		})
		if score > best {
			best = score
			start = min(max(0, i+evidenceStride-evidenceLimit/2), len(text)-evidenceLimit)
		}
	}
	if best == 0 && locator != "" {
		start = locateEnglishPassage(text, locator)
	}
	return string(text[start : start+evidenceLimit]), start
}

// locateEnglishPassage 仅在问题词零命中时使用搜索片段定位。
// 用连续五个英文词或数字匹配已抓取页面，返回值仅为原文中的字符位置。
func locateEnglishPassage(text []rune, locator string) int {
	type phrase [5]string
	phrases := func(s string, visit func(phrase)) {
		var words phrase
		for word := range strings.FieldsFuncSeq(strings.ToLower(s), func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') }) {
			copy(words[:], words[1:])
			words[len(words)-1] = word
			if words[0] != "" {
				visit(words)
			}
		}
	}
	hints := map[phrase]bool{}
	phrases(locator[:min(len(locator), 8192)], func(p phrase) { hints[p] = true })
	if len(hints) == 0 {
		return 0
	}
	best, start := 0, 0
	matches := map[phrase]bool{}
	for i := 0; i < len(text); i += evidenceStride {
		clear(matches)
		phrases(string(text[i:min(i+2*evidenceStride, len(text))]), func(p phrase) {
			if hints[p] {
				matches[p] = true
			}
		})
		if len(matches) > best {
			best = len(matches)
			start = min(max(0, i+evidenceStride-evidenceLimit/2), len(text)-evidenceLimit)
		}
	}
	return start
}
