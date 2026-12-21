// Package turbo 校验自动文档的可追溯来源。
package turbo

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"cognik/internal/shared/pkg/textutil"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	tableast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

const referenceHeading = "\n\n## 来源\n"

var citationIndex = regexp.MustCompile(`\[([0-9]+)\]`)
var citationMarkdown = goldmark.New(goldmark.WithExtensions(extension.Linkify, extension.Table))

// sourceIdentity 使用抓取最终地址，按可注册域归并同一站点的子域。
func sourceIdentity(raw string) (string, string, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		strings.ContainsAny(raw, "()<>\\\r\n") || textutil.HasPrivateHint(raw) {
		return "", "", false
	}
	host, err := idna.Lookup.ToASCII(strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")))
	if err != nil || net.ParseIP(host) != nil {
		return "", "", false
	}
	domain, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return "", "", false
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u.String(), domain, true
}

// normalizeEvidenceText 统一抓取和引用的空白，保留原文大小写及标点。
func normalizeEvidenceText(body string) string {
	return strings.Join(strings.Fields(body), " ")
}

// referenceBlock 只接受可见正文中的编号。文档链接由实际取证的来源统一生成。
func referenceBlock(body string, sources []ResearchSource) (string, error) {
	block, _, err := inspectReferences(body, sources)
	return block, err
}

// citedBlock 是可复核的段落、列表项或表格行，编号由解析顺序确定。
type citedBlock struct {
	Number  int    `json:"block"`
	Text    string `json:"text"`
	Sources []int  `json:"sources"`
}

// inspectReferences 同时校验引用清单并生成供复核模型逐段检查的正文单元。
func inspectReferences(body string, sources []ResearchSource) (string, []citedBlock, error) {
	if textutil.HasPrivateHint(body) || len(body) > 32000 || strings.Contains(body, "\n## 来源") {
		return "", nil, errors.New("正文须遵守长度和隐私约束，并省略来源章节")
	}
	input := []byte(body)
	document := citationMarkdown.Parser().Parse(text.NewReader(input))
	var prose, visible strings.Builder
	var heading, tableHeader string
	var lastCited ast.Node
	var blocks []citedBlock
	used := make(map[int]bool)
	err := ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			switch node.Kind() {
			case tableast.KindTableCell:
				if node.NextSibling() != nil {
					prose.WriteString(" | ")
					visible.WriteString(" | ")
				}
			case ast.KindHeading, tableast.KindTableHeader:
				value := strings.TrimSpace(visible.String())
				if node.Kind() == ast.KindHeading {
					heading = strings.TrimSpace(heading + "\n" + value)
				} else {
					if node.NextSibling() == nil {
						return ast.WalkStop, errors.New("表格缺少有引用的数据行")
					}
					tableHeader = value + "\n"
				}
				prose.Reset()
				visible.Reset()
			case tableast.KindTable:
				tableHeader = ""
			case ast.KindParagraph, ast.KindTextBlock, tableast.KindTableRow:
				segment := strings.TrimSpace(visible.String())
				citations := prose.String()
				prose.Reset()
				visible.Reset()
				if segment == "" && node.Kind() != tableast.KindTableRow {
					return ast.WalkContinue, nil
				}
				block := citedBlock{Number: len(blocks) + 1, Text: strings.TrimSpace(heading + "\n" + tableHeader + segment)}
				seen := make(map[int]bool)
				for _, match := range citationIndex.FindAllStringSubmatch(citations, -1) {
					index, err := strconv.Atoi(match[1])
					if err != nil || index < 1 || index > len(sources) {
						return ast.WalkStop, fmt.Errorf("第 %d 个正文单元的引用编号超出来源范围", block.Number)
					}
					if !seen[index] {
						seen[index], used[index] = true, true
						block.Sources = append(block.Sources, index)
					}
				}
				if len(block.Sources) == 0 {
					return ast.WalkStop, fmt.Errorf("第 %d 个正文单元缺少引用", block.Number)
				}
				blocks = append(blocks, block)
				heading = ""
				lastCited = node
			}
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Link, *ast.AutoLink, *ast.Image, *ast.RawHTML, *ast.HTMLBlock:
			return ast.WalkStop, errors.New("正文只能用来源编号，不能包含链接、图片或 HTML")
		case *ast.CodeSpan:
			prose.WriteByte(' ')
			visible.WriteByte('`')
			visible.Write(n.Text(input))
			visible.WriteByte('`')
			return ast.WalkSkipChildren, nil
		case *ast.CodeBlock, *ast.FencedCodeBlock:
			// 代码随同一容器中紧邻的引用段落复核，代码内容中的数字不充当引用。
			if lastCited == nil || node.PreviousSibling() != lastCited {
				return ast.WalkStop, errors.New("代码块前缺少同一层级且紧邻的带引用说明")
			}
			block := &blocks[len(blocks)-1]
			block.Text += "\n\n" + string(node.Lines().Value(input))
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			value := n.Segment.Value(input)
			prose.Write(value)
			visible.Write(value)
			if n.SoftLineBreak() || n.HardLineBreak() {
				prose.WriteByte('\n')
				visible.WriteByte('\n')
			}
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return "", nil, err
	}
	if heading != "" {
		return "", nil, errors.New("最后一个标题后缺少带引用的正文")
	}
	domains := make(map[string]bool)
	bodies := make(map[string]bool)
	var block strings.Builder
	for i, source := range sources {
		if !used[i+1] {
			continue
		}
		address, domain, ok := sourceIdentity(source.URL)
		body := normalizeEvidenceText(source.Body)
		if !ok || body == "" {
			return "", nil, errors.New("引用对应的来源地址或正文无效")
		}
		domains[domain] = true
		bodies[body] = true
		if source.Anchor != "" {
			address += "#" + url.PathEscape(source.Anchor)
		}
		fmt.Fprintf(&block, "- [%d] <%s>\n", i+1, address)
	}
	if len(domains) < 2 || len(bodies) < 2 {
		return "", nil, errors.New("需引用至少两个不同注册域的不同正文")
	}
	return strings.TrimSpace(block.String()), blocks, nil
}
