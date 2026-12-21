// Package local 实现本地纯 Go 文档解析降级引擎。
//
// docx.go 实现 DOCX (OOXML) 文件的文本与图片提取。
//
// 文本提取使用 Go 标准库 archive/zip + encoding/xml，
// 优先按命名空间匹配，命名空间不匹配时回退到标签名正则匹配（兼容非标准生成器）。
// 正文与图片优先按包内关系定位，不访问外部资源。
package local

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
)

// ParseDocx 解析 DOCX 文件的正文与包内图片。
func ParseDocx(reader io.Reader) (*ParseResult, error) {
	b, err := io.ReadAll(io.LimitReader(reader, maxDocumentSize))
	if err != nil {
		return nil, fmt.Errorf("读取 DOCX 文件失败: %w", err)
	}
	if len(b) >= maxDocumentSize {
		return nil, fmt.Errorf("DOCX 超过大小上限 %dMB", maxDocumentSize/(1024*1024))
	}

	return ParseDocxAt(bytes.NewReader(b), int64(len(b)))
}

// ParseDocxAt 直接读取 ZIP，限制正文和媒体的解压总量。
func ParseDocxAt(reader io.ReaderAt, size int64) (*ParseResult, error) {
	zipReader, err := zip.NewReader(reader, size)
	if err != nil {
		return nil, fmt.Errorf("打开 DOCX ZIP 失败: %w", err)
	}
	parts, err := docxParts(zipReader)
	if err != nil {
		return nil, err
	}
	main, err := docxMainPart(parts)
	if err != nil {
		return nil, err
	}
	media, err := docxMediaParts(parts, main.Name)
	if err != nil {
		return nil, err
	}
	total := main.UncompressedSize64
	if total > maxDocumentSize {
		return nil, fmt.Errorf("DOCX 正文与图片的解压总量超过 %dMB", maxDocumentSize/(1024*1024))
	}
	for _, entry := range media {
		if entry.UncompressedSize64 > uint64(maxDocumentSize)-total {
			return nil, fmt.Errorf("DOCX 正文与图片的解压总量超过 %dMB", maxDocumentSize/(1024*1024))
		}
		total += entry.UncompressedSize64
	}

	documentXML, err := readDocxPart(main, maxDocumentSize)
	if err != nil {
		return nil, fmt.Errorf("读取 DOCX 主正文失败: %w", err)
	}
	text, err := extractDocxText(documentXML)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		text = extractDocxTextRegex(documentXML)
	}
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("DOCX 主正文为空")
	}

	result := &ParseResult{Markdown: text}

	imgEntries := extractDocxImages(media)
	if len(imgEntries) > 0 {
		images := make(map[string][]byte, len(imgEntries))
		var refs strings.Builder
		for _, e := range imgEntries {
			images[e.name] = e.data
			refs.WriteString("\n\n![](images/")
			refs.WriteString(e.name)
			refs.WriteString(")")
		}
		result.Images = images
		result.Markdown = text + refs.String()
	}

	return result, nil
}

const (
	docxRelationshipNS   = "http://schemas.openxmlformats.org/package/2006/relationships"
	docxTransitionalRel  = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/"
	docxStrictRel        = "http://purl.oclc.org/ooxml/officeDocument/relationships/"
	docxTransitionalNS   = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	docxStrictNS         = "http://purl.oclc.org/ooxml/wordprocessingml/main"
	maxDocxRelationships = 1 << 20
)

type docxRelationship struct {
	Type   string `xml:"Type,attr"`
	Target string `xml:"Target,attr"`
	Mode   string `xml:"TargetMode,attr"`
}

// docxParts 建立包内名称索引并拒绝大小写不同的重复部件。
func docxParts(zipReader *zip.Reader) (map[string]*zip.File, error) {
	parts := make(map[string]*zip.File, len(zipReader.File))
	for _, entry := range zipReader.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		key := strings.ToLower(entry.Name)
		if _, exists := parts[key]; exists {
			return nil, fmt.Errorf("DOCX 存在重复部件名称")
		}
		parts[key] = entry
	}
	return parts, nil
}

// docxMainPart 使用包级关系定位唯一主正文，兼容缺少关系表的旧包。
func docxMainPart(parts map[string]*zip.File) (*zip.File, error) {
	root := parts["_rels/.rels"]
	if root == nil {
		if main := parts["word/document.xml"]; main != nil {
			return main, nil
		}
		return nil, fmt.Errorf("DOCX 缺少正文关系")
	}
	relationships, err := readDocxRelationships(root)
	if err != nil {
		return nil, err
	}
	var main *zip.File
	for _, rel := range relationships {
		if rel.Type != docxTransitionalRel+"officeDocument" && rel.Type != docxStrictRel+"officeDocument" {
			continue
		}
		if main != nil {
			return nil, fmt.Errorf("DOCX 存在多个主正文关系")
		}
		main = resolveDocxTarget(parts, "", rel)
		if main == nil {
			return nil, fmt.Errorf("DOCX 主正文关系未指向有效的包内文件")
		}
	}
	if main == nil {
		return nil, fmt.Errorf("DOCX 缺少主正文关系")
	}
	return main, nil
}

// docxMediaParts 收集历史媒体目录与正文显式引用的包内图片。
func docxMediaParts(parts map[string]*zip.File, main string) ([]*zip.File, error) {
	media := make(map[string]*zip.File)
	for name, entry := range parts {
		if strings.HasPrefix(name, "word/media/") && entry.Name != main {
			media[name] = entry
		}
	}
	relName := path.Join(path.Dir(main), "_rels", path.Base(main)+".rels")
	if part := parts[strings.ToLower(relName)]; part != nil {
		relationships, err := readDocxRelationships(part)
		if err != nil {
			return nil, err
		}
		for _, rel := range relationships {
			if rel.Type == docxTransitionalRel+"image" || rel.Type == docxStrictRel+"image" {
				if image := resolveDocxTarget(parts, main, rel); image != nil && image.Name != main {
					media[strings.ToLower(image.Name)] = image
				}
			}
		}
	}
	result := make([]*zip.File, 0, len(media))
	for _, entry := range media {
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

// resolveDocxTarget 解析内部部件相对路径，并限制目标在 ZIP 内。
func resolveDocxTarget(parts map[string]*zip.File, source string, rel docxRelationship) *zip.File {
	if rel.Mode != "" && rel.Mode != "Internal" {
		return nil
	}
	target, err := url.Parse(rel.Target)
	if err != nil || target.IsAbs() || target.Host != "" || target.Opaque != "" ||
		target.ForceQuery || target.RawQuery != "" || strings.Contains(rel.Target, "#") ||
		strings.ContainsAny(target.Path, "\\\x00") || target.Path == "" || strings.HasSuffix(target.Path, "/") {
		return nil
	}
	encoded := target.EscapedPath()
	if strings.Contains(strings.ToLower(encoded), "%2f") {
		return nil
	}
	base := path.Dir(source)
	if strings.HasPrefix(encoded, "/") {
		base, encoded = "", strings.TrimPrefix(encoded, "/")
	}
	name := path.Join(base, encoded)
	decoded, err := url.PathUnescape(name)
	if err != nil || decoded == "." || decoded == ".." || strings.HasPrefix(decoded, "../") ||
		strings.HasPrefix(decoded, "/") || path.Clean(decoded) != decoded {
		return nil
	}
	if entry := parts[strings.ToLower(name)]; entry != nil {
		return entry
	}
	return parts[strings.ToLower(decoded)]
}

func readDocxRelationships(part *zip.File) ([]docxRelationship, error) {
	contents, err := readDocxPart(part, maxDocxRelationships)
	if err != nil {
		return nil, fmt.Errorf("读取 DOCX 关系表失败: %w", err)
	}
	var parsed struct {
		XMLName xml.Name           `xml:"Relationships"`
		Items   []docxRelationship `xml:"Relationship"`
	}
	if err := xml.Unmarshal(contents, &parsed); err != nil || parsed.XMLName.Space != docxRelationshipNS {
		return nil, fmt.Errorf("DOCX 关系表格式无效")
	}
	return parsed.Items, nil
}

// readDocxPart 同时约束 ZIP 声明的大小和实际读取量。
func readDocxPart(part *zip.File, limit int64) ([]byte, error) {
	if part.UncompressedSize64 > uint64(limit) {
		return nil, fmt.Errorf("部件解压量超过上限")
	}
	reader, err := part.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("部件解压量超过上限")
	}
	return data, err
}

// extractDocxImages 按已排序的包内路径生成稳定的图片名称。
func extractDocxImages(media []*zip.File) []imageEntry {
	var entries []imageEntry
	for i, f := range media {
		data, err := readDocxPart(f, int64(f.UncompressedSize64))
		if err != nil || len(data) == 0 {
			continue
		}
		ext := strings.TrimPrefix(path.Ext(f.Name), ".")
		if ext == "" {
			ext = "png"
		}
		entries = append(entries, imageEntry{
			name: fmt.Sprintf("img%d.%s", i+1, ext),
			data: data,
		})
	}

	return entries
}

// findZipFile 在 ZIP 中按名称查找文件。
func findZipFile(zipReader *zip.Reader, name string) *zip.File {
	for _, f := range zipReader.File {
		if f.Name == name {
			return f
		}
	}
	return nil
}

// =============================================================================
// DOCX XML 结构化解析
// =============================================================================

// docxDocument DOCX document.xml 的 XML 结构，支持标准 OOXML 命名空间。
type docxDocument struct {
	XMLName xml.Name `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main document"`
	Body    docxBody `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main body"`
}

type docxBody struct {
	Paragraphs []docxParagraph `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main p"`
	Tables     []docxTable     `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main tbl"`
}

type docxParagraph struct {
	Runs []docxRun `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main r"`
}

type docxRun struct {
	Text    string `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main t"`
	TabChar string `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main tab"` // 制表符
	LineBrk string `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main br"`  // 换行
}

type docxTable struct {
	Rows []docxTableRow `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main tr"`
}

type docxTableRow struct {
	Cells []docxTableCell `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main tc"`
}

type docxTableCell struct {
	Paragraphs []docxParagraph `xml:"http://schemas.openxmlformats.org/wordprocessingml/2006/main p"`
}

// extractDocxText 从 DOCX XML 中提取文本（结构化解析）。
func extractDocxText(xmlData []byte) (string, error) {
	var doc docxDocument
	reader := docxNamespaceReader{xml.NewDecoder(bytes.NewReader(xmlData))}
	if err := xml.NewTokenDecoder(reader).Decode(&doc); err != nil {
		return "", fmt.Errorf("解析 DOCX XML 失败: %w", err)
	}

	var buf strings.Builder

	// 段落文本
	for _, para := range doc.Body.Paragraphs {
		text := extractParagraphText(para)
		if text != "" {
			buf.WriteString(text)
			buf.WriteByte('\n')
		}
	}

	// 表格文本
	for _, table := range doc.Body.Tables {
		for _, row := range table.Rows {
			var rowText []string
			for _, cell := range row.Cells {
				var cellBuf strings.Builder
				for _, para := range cell.Paragraphs {
					cellBuf.WriteString(extractParagraphText(para))
				}
				rowText = append(rowText, strings.TrimSpace(cellBuf.String()))
			}
			if len(rowText) > 0 {
				buf.WriteString(strings.Join(rowText, " | "))
				buf.WriteByte('\n')
			}
		}
		buf.WriteByte('\n')
	}

	return strings.TrimSpace(buf.String()), nil
}

// docxNamespaceReader 将 Strict 正文令牌映射到同一结构化提取路径。
type docxNamespaceReader struct{ *xml.Decoder }

func (r docxNamespaceReader) Token() (xml.Token, error) {
	token, err := r.Decoder.Token()
	switch tag := token.(type) {
	case xml.StartElement:
		if tag.Name.Space == docxStrictNS {
			tag.Name.Space = docxTransitionalNS
			token = tag
		}
	case xml.EndElement:
		if tag.Name.Space == docxStrictNS {
			tag.Name.Space = docxTransitionalNS
			token = tag
		}
	}
	return token, err
}

// extractParagraphText 从段落中提取文本（含 tab/br 语义标记）。
func extractParagraphText(para docxParagraph) string {
	var buf strings.Builder
	for _, run := range para.Runs {
		if run.TabChar != "" || run.LineBrk != "" {
			buf.WriteByte('\n')
		}
		if run.Text != "" {
			buf.WriteString(run.Text)
		}
	}
	return strings.TrimSpace(buf.String())
}

// =============================================================================
// DOCX 正则回退解析
// =============================================================================

// extractDocxTextRegex 正则回退提取 DOCX 文本（兼容非标准命名空间）。
//
// 当命名空间不匹配导致结构化解析为空时启用此回退。
// 直接匹配 <w:t...>...</w:t> 标签，忽略命名空间前缀差异。
//
// 段落边界检测：判断 </w:p> 是否落在当前文本节点与下一个 w:t 之间，
// 避免长文本节点中后段的段落标记被遗漏。
var docxTextRegex = regexp.MustCompile(`<w:t[^>]*>([^<]*)</w:t>`)
var docxTabRegex = regexp.MustCompile(`<w:tab[^>]*/>`)
var docxBrRegex = regexp.MustCompile(`<w:br[^>]*/>`)
var docxParaEndRegex = regexp.MustCompile(`</w:p>`)

func extractDocxTextRegex(xmlData []byte) string {
	s := string(xmlData)

	// 提取所有 w:t 文本节点
	matches := docxTextRegex.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return ""
	}

	// 所有 w:t 标签的匹配位置
	matchIndices := docxTextRegex.FindAllStringSubmatchIndex(s, -1)

	// 段落边界位置（</w:p> 的结束位置）
	paraEnds := docxParaEndRegex.FindAllStringIndex(s, -1)

	var buf strings.Builder
	tagIdx := 0
	for i, m := range matchIndices {
		// 检查当前 w:t 前是否有 tab 或 br 标记
		region := s[tagIdx:m[0]]
		if docxTabRegex.MatchString(region) || docxBrRegex.MatchString(region) {
			buf.WriteByte('\n')
		}
		buf.WriteString(matches[i][1])
		tagIdx = m[1]

		// 确定下一个 w:t 的起始位置（或字符串末尾）作为段落边界搜索窗口上限
		nextTagStart := len(s)
		if i+1 < len(matchIndices) {
			nextTagStart = matchIndices[i+1][0]
		}

		// 检查当前 w:t 和下一个 w:t 之间是否有段落结束标记
		for _, pe := range paraEnds {
			if pe[1] > m[0] && pe[1] <= nextTagStart {
				buf.WriteByte('\n')
				break
			}
		}
	}

	return strings.TrimSpace(buf.String())
}
