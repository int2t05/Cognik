// Package parser_test 提供 parser 包及子包的集成测试。
//
// docx_test.go 测试 DOCX 格式解析（通过 local 子包和 parser.Parser 双重验证）。
package parser_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"cognik/internal/parser"
	"cognik/internal/parser/local"

	"github.com/stretchr/testify/require"
)

const testWordNS = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
const testStrictWordNS = "http://purl.oclc.org/ooxml/wordprocessingml/main"
const testOfficeRel = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/"
const testStrictOfficeRel = "http://purl.oclc.org/ooxml/officeDocument/relationships/"

func docxBodyFixture(namespace, text string) string {
	return fmt.Sprintf(`<d:document xmlns:d="%s"><d:body><d:p><d:r><d:t>%s</d:t></d:r></d:p></d:body></d:document>`, namespace, text)
}

func docxRelationshipsFixture(items ...string) string {
	return `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		strings.Join(items, "") + `</Relationships>`
}

func zipDocxFixture(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var doc bytes.Buffer
	writer := zip.NewWriter(&doc)
	for name, text := range parts {
		part, err := writer.Create(name)
		require.NoError(t, err)
		_, err = part.Write([]byte(text))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return doc.Bytes()
}

// 通过包级关系解析正文，按该正文的关系解析不在惯用目录里的图片。
func TestDocxReadsRelocatedStrictBodyAndImages(t *testing.T) {
	image, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+XfZkAAAAASUVORK5CYII=")
	require.NoError(t, err)
	contents := zipDocxFixture(t, map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="png" ContentType="image/png"/><Override PartName="/custom/%E6%AD%A3%E6%96%87.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"_rels/.rels": docxRelationshipsFixture(
			`<Relationship Id="rId1" Type="` + testStrictOfficeRel + `officeDocument" Target="/CUSTOM/%e6%ad%a3%e6%96%87.xml"/>`,
		),
		"custom/%E6%AD%A3%E6%96%87.xml": docxBodyFixture(testStrictWordNS, "关系指向的正文"),
		"word/document.xml":             docxBodyFixture(testWordNS, "非关联的旧正文"),
		"custom/_rels/%E6%AD%A3%E6%96%87.xml.rels": docxRelationshipsFixture(
			`<Relationship Id="rId2" Type="`+testStrictOfficeRel+`image" Target="../assets/chart.png"/>`,
			`<Relationship Id="rId3" Type="`+testStrictOfficeRel+`image" Target="https://example.invalid/remote.png" TargetMode="External"/>`,
		),
		"assets/chart.png": string(image),
	})
	result, err := parser.NewParser().Parse(bytes.NewReader(contents), "docx")
	require.NoError(t, err)
	sum := sha256.Sum256(image)
	imageName := fmt.Sprintf("%x.png", sum[:8])
	require.Equal(t, "关系指向的正文\n\n![](../../image/"+imageName+")", result.Markdown)
	require.Equal(t, map[string][]byte{imageName: image}, result.Images)
}

func TestDocxRejectsInvalidOrAmbiguousMainRelationship(t *testing.T) {
	const normal = `<Relationship Id="a" Type="` + testOfficeRel + `officeDocument" Target="word/document.xml"/>`
	for _, test := range []struct{ name, relations, failure string }{
		{"多个主正文", docxRelationshipsFixture(normal, strings.Replace(normal, `Id="a"`, `Id="b"`, 1)), "多个主正文"},
		{"外部主正文", docxRelationshipsFixture(strings.Replace(normal, `Target="word/document.xml"`, `Target="https://example.invalid/document.xml" TargetMode="External"`, 1)), "包内文件"},
		{"越出包根", docxRelationshipsFixture(strings.Replace(normal, "word/document.xml", "../word/document.xml", 1)), "包内文件"},
		{"主正文不存在", docxRelationshipsFixture(strings.Replace(normal, "word/document.xml", "elsewhere.xml", 1)), "包内文件"},
		{"关系表无正文", docxRelationshipsFixture(), "缺少主正文"},
	} {
		t.Run(test.name, func(t *testing.T) {
			contents := zipDocxFixture(t, map[string]string{
				"_rels/.rels": test.relations, "word/document.xml": docxBodyFixture(testWordNS, "不应回退的正文"),
			})
			_, err := local.ParseDocxAt(bytes.NewReader(contents), int64(len(contents)))
			require.ErrorContains(t, err, test.failure)
		})
	}
}

func TestDocxKeepsLegacyMainPathWithoutRelationships(t *testing.T) {
	contents := zipDocxFixture(t, map[string]string{"word/document.xml": docxBodyFixture(testWordNS, "历史正文")})
	result, err := local.ParseDocxAt(bytes.NewReader(contents), int64(len(contents)))
	require.NoError(t, err)
	require.Equal(t, "历史正文", result.Markdown)
}

// TestParseDocx 验证 DOCX 解析基本功能（直接调用 local.ParseDocx）。
func TestParseDocx(t *testing.T) {
	docxBytes := createMinimalDocx(t)
	result, err := local.ParseDocx(bytes.NewReader(docxBytes))
	if err != nil {
		t.Fatalf("DOCX 解析失败: %v", err)
	}
	if result.Markdown == "" {
		t.Error("DOCX 解析不应返回空内容")
	}
	if !strings.Contains(result.Markdown, "DOCX") {
		t.Error("DOCX 解析应包含文档内容")
	}
	if !strings.Contains(result.Markdown, "运维文档测试") {
		t.Error("DOCX 解析应包含中文内容")
	}
}

// TestParser_DOCX_ThroughParser 通过 Parser.Parse 路由验证 DOCX 解析。
func TestParser_DOCX_ThroughParser(t *testing.T) {
	p := parser.NewParser()

	docxBytes := createMinimalDocx(t)
	result, err := p.Parse(bytes.NewReader(docxBytes), "docx")
	if err != nil {
		t.Fatalf("DOCX 解析失败: %v", err)
	}
	if !strings.Contains(result.Markdown, "DOCX") {
		t.Error("DOCX 解析应包含文档内容")
	}
	if !strings.Contains(result.Markdown, "运维文档测试") {
		t.Error("DOCX 解析应包含中文内容")
	}
	if !strings.Contains(result.Markdown, "VPN") {
		t.Error("DOCX 解析应包含第二段内容")
	}
}
