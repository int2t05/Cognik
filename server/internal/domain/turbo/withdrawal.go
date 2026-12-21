package turbo

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"cognik/internal/infra/adapter"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/textutil"
)

func canReplaceSources(checks []sourceCheck) bool {
	var missing int
	for _, c := range checks {
		if c.AddressChanged || c.State == "unavailable" {
			return false
		}
		if c.State == "gone" || c.State == "notice" {
			missing++
		}
	}
	return missing > 0 && missing < len(checks)
}

// 仅在本轮证据副本中填补撤回编号。新清单和整篇正文仍须一起通过逐条复核。
func (r *Researcher) replaceSources(ctx context.Context, item model.Ticket, content string, sources []ResearchSource, checks []sourceCheck) (string, string, error) {
	if r.search == nil || strings.TrimSpace(item.Description) == "" || localResearchOnly(item) {
		return "", "无法公开补搜，需人工核查", nil
	}
	body, refs, ok := strings.Cut(content, referenceHeading)
	list, blocks, err := inspectReferences(body, sources)
	if !ok || err != nil || list != strings.TrimSpace(refs) {
		return "", "原引用清单不匹配，需人工核查", nil
	}
	used := make(map[int]bool)
	for _, block := range blocks {
		for _, n := range block.Sources {
			used[n-1] = true
		}
	}
	var slots []int
	domains, pages, excerpts := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, s := range sources {
		_, domain, valid := sourceIdentity(s.URL)
		if !valid || s.Version == nil {
			return "", "来源版本缺失，需人工核查", nil
		}
		domains[domain], pages[s.Version.PageSHA256], excerpts[normalizeEvidenceText(s.Body)] = true, true, true
		if _, requested, ok := sourceIdentity(s.Version.RequestedURL); ok {
			domains[requested] = true
		}
		if checks[i].State == "gone" || checks[i].State == "notice" {
			if !used[i] {
				return "", "存在未引用的撤回来源，需核对来源清单", nil
			}
			slots = append(slots, i)
		}
	}
	if len(slots) == 0 || len(slots) == len(used) {
		return "", "没有可保留的原始引文，需人工核查", nil
	}
	const batchSize = 4
	const limit = 2 * batchSize
	results, err := r.search.Search(ctx, item.Description, limit+len(sources))
	if err != nil {
		return "", "", err
	}
	var targets []adapter.WebSearchResult
	requested := make(map[string]bool)
	for _, result := range results {
		if address, domain, ok := sourceIdentity(result.URL); ok && !domains[domain] && !requested[address] {
			requested[address] = true
			targets = append(targets, result)
			if len(targets) == limit {
				break
			}
		}
	}
	var candidates []replacement
	var chosen []int
	hasOptions := commandOption.MatchString(body)
	for len(targets) > 0 && ctx.Err() == nil {
		size := min(batchSize, len(targets))
		// 限制慢站占用整轮补证时间。原文仅用于本地选段，不进入搜索请求。
		batchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var covered bool
		batch := make([]ResearchSource, size)
		remaining := size
		base := len(candidates)
		r.visitSources(batchCtx, targets[:size], item.Description+" "+body, func(i int, s ResearchSource) bool {
			batch[i] = s
			remaining--
			// 仅命令补证允许提前结束最后一个慢请求，已返回页面仍按搜索排名比较。
			if remaining > 0 && (!hasOptions || remaining != 1) {
				return true
			}
			candidates = candidates[:base]
			for _, source := range batch {
				address, domain, valid := sourceIdentity(source.URL)
				excerpt := normalizeEvidenceText(source.Body)
				if !valid || domains[domain] || source.Version == nil || pages[source.Version.PageSHA256] || excerpt == "" || excerpts[excerpt] ||
					textutil.HasPrivateHint(source.Body) || textutil.HasPrivateHint(source.TableHeader) {
					continue
				}
				source.URL = address
				candidates = append(candidates, replacement{source, domain, excerpt})
			}
			chosen, covered = matchReplacements(slots, blocks, candidates)
			return !covered
		})
		cancel()
		if covered {
			break
		}
		targets = targets[size:]
	}
	if chosen == nil {
		return "", "独立替代来源不足，保留原版本", ctx.Err()
	}
	updated := slices.Clone(sources)
	for i, index := range chosen {
		updated[slots[i]] = candidates[index].source
	}
	list, err = referenceBlock(body, updated)
	if err != nil {
		return "", "替代来源未通过独立性检查", nil
	}
	copy(sources, updated)
	return body + referenceHeading + list, "", nil
}

type replacement struct {
	source          ResearchSource
	domain, excerpt string
}

// 最多八页补三个编号。相关性只决定送审顺序，不能代替逐条引文核验。
func matchReplacements(slots []int, blocks []citedBlock, candidates []replacement) ([]int, bool) {
	if len(candidates) < len(slots) {
		return nil, false
	}
	type score struct{ missing, terms int }
	scores := make([][]score, len(slots))
	for i, slot := range slots {
		terms := make(map[string]int)
		options := make(map[string]bool)
		for _, block := range blocks {
			if !slices.Contains(block.Sources, slot+1) {
				continue
			}
			text := citationIndex.ReplaceAllString(block.Text, "")
			addEvidenceTerms(terms, text)
			for _, opt := range commandOption.FindAllString(text, -1) {
				options[opt] = true
			}
		}
		scores[i] = make([]score, len(candidates))
		for j, c := range candidates {
			s := &scores[i][j]
			if len(options) > 0 {
				matched := make(map[string]bool)
				for _, opt := range commandOption.FindAllString(c.source.Body, -1) {
					if options[opt] {
						matched[opt] = true
					}
				}
				s.missing = len(options) - len(matched)
			}
			seen := make(map[string]bool)
			evidenceTerms(strings.ToLower(c.source.TableHeader+" "+c.source.Body), func(term string) {
				if terms[term] > 0 && !seen[term] {
					s.terms += terms[term]
					seen[term] = true
				}
			})
			if len(options) == 0 && len(terms) > 0 && s.terms == 0 {
				s.missing++
			}
		}
	}
	var bestScore score
	var best []int
	var visit func([]int, score)
	visit = func(path []int, total score) {
		if len(path) == len(slots) {
			if best == nil || total.missing < bestScore.missing || (total.missing == bestScore.missing && total.terms > bestScore.terms) {
				best, bestScore = slices.Clone(path), total
			}
			return
		}
		for j, c := range candidates {
			if slices.ContainsFunc(path, func(k int) bool {
				p := candidates[k]
				return p.domain == c.domain || p.excerpt == c.excerpt || p.source.Version.PageSHA256 == c.source.Version.PageSHA256
			}) {
				continue
			}
			s := scores[len(path)][j]
			visit(append(path, j), score{total.missing + s.missing, total.terms + s.terms})
		}
	}
	visit(nil, score{})
	return best, best != nil && bestScore.missing == 0
}

// 工单仅记录复核时使用的正文单元编号，不向工单读者复制文章内容。
func withdrawalImpact(content string, evidence []byte, checks []sourceCheck) string {
	const unknown = "无法核对来源清单，请复查全文"
	body, references, ok := strings.Cut(content, referenceHeading)
	var sources []ResearchSource
	if !ok || json.Unmarshal(evidence, &sources) != nil || len(sources) != len(checks) {
		return unknown
	}
	list, blocks, err := inspectReferences(body, sources)
	if err != nil || list != strings.TrimSpace(references) {
		return unknown
	}
	var all, partial []int
	for _, block := range blocks {
		affected := 0
		for _, index := range block.Sources {
			switch checks[index-1].State {
			case "gone", "notice":
				affected++
			}
		}
		if affected == len(block.Sources) {
			all = append(all, block.Number)
		} else if affected > 0 {
			partial = append(partial, block.Number)
		}
	}
	var notes []string
	if len(all) > 0 {
		notes = append(notes, fmt.Sprintf("全部引文出现撤回信号的正文单元 %v", all))
	}
	if len(partial) > 0 {
		notes = append(notes, fmt.Sprintf("部分引文出现撤回信号的正文单元 %v", partial))
	}
	if len(notes) == 0 {
		return "正文未引用该撤回来源"
	}
	return strings.Join(notes, "；") + "，请按段落和表格数据行顺序复核"
}

// 仅识别指向本页的明确声明，避免将正文中讨论其他文章撤稿的内容误判为本页撤稿。
var withdrawalStatement = regexp.MustCompile(`(?i)^(?:(?:本文|本篇文章|本论文|本通知|本公告|本文件|本指南)(?:已经|已)(?:被)?(?:撤稿|撤回|撤销|废止)|this (?:article|paper|notice|document|guidance) (?:has been|is) (?:retracted|withdrawn))(?:[。.!！]|$)`)
var withdrawalTitle = regexp.MustCompile(`(?i)^(?:\[(?:retracted|withdrawn|已撤稿|已撤回)\]|【(?:已撤稿|已撤回)】|(?:retracted|withdrawn|已撤稿|已撤回)[:：])`)

func hasWithdrawalNotice(title, body string) bool {
	title = strings.TrimSpace(title)
	if withdrawalTitle.MatchString(title) || withdrawalStatement.MatchString(title) {
		return true
	}
	// 允许正文先出现标题，再出现状态行。限制扫描范围，不搜索全文。
	for i := 0; i < 3 && body != ""; i++ {
		line, rest, _ := strings.Cut(body, "\n")
		body = rest
		line = strings.Trim(strings.TrimSpace(line), "#* \t")
		if withdrawalStatement.MatchString(line) || (i == 0 && withdrawalTitle.MatchString(line)) {
			return true
		}
	}
	return false
}
