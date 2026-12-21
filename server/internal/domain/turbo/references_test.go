// Package turbo 验证已取证引用的结构边界。
package turbo

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWithdrawalImpact(t *testing.T) {
	sources := []ResearchSource{
		{URL: "https://a.example.org/a", Body: "A"},
		{URL: "https://b.example.net/b", Body: "B"},
		{URL: "https://c.example.com/c", Body: "C"},
	}
	body := "步骤一 [1] [2]。\n\n| 条目 | 来源 |\n| --- | --- |\n| 步骤二 | [2] |\n| 步骤三 | [1] |"
	list, err := referenceBlock(body, sources)
	if err != nil {
		t.Fatal(err)
	}
	content := body + referenceHeading + list
	raw, err := json.Marshal(sources)
	if err != nil {
		t.Fatal(err)
	}
	checks := []sourceCheck{{State: "unchanged"}, {State: "notice"}, {State: "gone"}}
	want := "全部引文出现撤回信号的正文单元 [2]；部分引文出现撤回信号的正文单元 [1]，请按段落和表格数据行顺序复核"
	if got := withdrawalImpact(content, raw, checks); got != want {
		t.Fatal(got)
	}
	checks[1].State = "unchanged"
	if got := withdrawalImpact(content, raw, checks); got != "正文未引用该撤回来源" {
		t.Fatal(got)
	}
	if got := withdrawalImpact(content+"错误", raw, checks); got != "无法核对来源清单，请复查全文" {
		t.Fatal(got)
	}
}

func TestReferenceBlockAdmitsOnlyVerifiedProseCitations(t *testing.T) {
	sourceA := ResearchSource{URL: "https://docs.example.co.uk/guide#method", Body: "Source A"}
	sourceB := ResearchSource{URL: "https://manual.example.org/help", Body: "Source B"}
	differentDomains := []ResearchSource{sourceA, sourceB}
	t.Run("独立来源并按编号生成链接", func(t *testing.T) {
		got, err := referenceBlock("### 验证步骤\n采用来源二 [2] 和来源一 [1]，保留代码 `int[32]`。", differentDomains)
		want := "- [1] <https://docs.example.co.uk/guide>\n- [2] <https://manual.example.org/help>"
		if err != nil || got != want {
			t.Fatalf("referenceBlock = %q, %v", got, err)
		}
	})
	for _, test := range []struct {
		name    string
		body    string
		sources []ResearchSource
	}{
		{"编号没有证据", "步骤 [1] [3]", differentDomains},
		{"正文另有未引用的段落", "原步骤 [1] [2]\n\n另一个未取证的操作。", differentDomains},
		{"链接冒充编号", "步骤 [1] [2] [1](https://unverified.example.net/)", differentDomains},
		{"裸链接绕过编号", "步骤 [1] [2] https://unverified.example.net/", differentDomains},
		{"标题带链接", "## [标题](https://unverified.example.net/)\n步骤 [1] [2]", differentDomains},
		{"正文图片", "步骤 [1] [2] ![图片](https://unverified.example.net/image)", differentDomains},
		{"HTML 链接", "步骤 [1] [2] <a href=\"https://unverified.example.net\">网站</a>", differentDomains},
		{"只在代码中引用", "步骤 [1]\n\n```\n[2]\n```", differentDomains},
		{"只在标题中引用", "## 结论 [2]\n步骤 [1]", differentDomains},
		{"没有引用引入的代码块", "```sh\npg_dump --example\n```\n\n操作说明 [1] [2]。", differentDomains},
		{"表格第二行缺引用", "| 条目 | 来源 |\n| --- | --- |\n| 步骤一 | [1] [2] |\n| 另一个未经核对的命令 | 无 |", differentDomains},
		{"表格引用藏在行内代码", "| 条目 | 来源 |\n| --- | --- |\n| 步骤一 | [1] [2] |\n| 步骤二 | `[2]` |", differentDomains},
		{"文末标题缺少后续正文", "操作说明 [1] [2]。\n\n## 无需校验", differentDomains},
		{"同一注册域的不同子域", "步骤 [1] [2]", []ResearchSource{sourceA, {URL: "https://support.example.co.uk/help", Body: "Source B"}}},
		{"不同注册域转载相同正文", "步骤 [1] [2]", []ResearchSource{sourceA, {URL: sourceB.URL, Body: " Source\n A "}}},
		{"同一页面不同锚点", "步骤 [1] [2]", []ResearchSource{sourceA, {URL: strings.ReplaceAll(sourceA.URL, "method", "result"), Body: "Source B"}}},
		{"来源未取得正文", "步骤 [1] [2]", []ResearchSource{sourceA, {URL: sourceB.URL}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got, err := referenceBlock(test.body, test.sources); err == nil {
				t.Fatalf("错误放行 %q", got)
			}
		})
	}
}

// 传给文档 Agent 的证据单元需呈现代码、标题和表格上下文。
func TestReferenceBlocksIncludeCodeAndTableContent(t *testing.T) {
	sources := []ResearchSource{
		{URL: "https://docs.example.org/guide", Body: "原文一"},
		{URL: "https://manual.example.net/help", Body: "原文二"},
	}
	body := "## 恢复步骤\n\n先检查摘要 `checksum[9]` [1]。\n\n```sh\npg_restore --list archive.dump\n```\n\n" +
		"| 操作 | 核对结果 |\n| --- | --- |\n| 校验 | 归档完整 [1] |\n| 恢复 | 文件齐备 [2] |"
	_, blocks, err := inspectReferences(body, sources)
	if err != nil || len(blocks) != 3 {
		t.Fatalf("没有得到三个可复核单元: %+v", blocks)
	}
	for i, want := range []struct {
		source int
		shown  []string
	}{
		{1, []string{"恢复步骤", "checksum[9]", "pg_restore --list archive.dump"}},
		{1, []string{"核对结果", "归档完整"}},
		{2, []string{"核对结果", "文件齐备"}},
	} {
		if len(blocks[i].Sources) != 1 || blocks[i].Sources[0] != want.source {
			t.Fatalf("第 %d 个单元来源不符: %+v", i+1, blocks[i])
		}
		for _, text := range want.shown {
			if !strings.Contains(blocks[i].Text, text) {
				t.Fatalf("第 %d 个单元缺少 %q: %+v", i+1, text, blocks[i])
			}
		}
	}
}

// 原文证据必须与具体段落和该段引用的来源对应。
func TestDocumentProofsRequireCoverageAndExactSourceText(t *testing.T) {
	sources := []ResearchSource{
		{URL: "https://docs.example.org/guide", Body: "记录备份完成时间。\n  恢复前核对归档摘要。"},
		{URL: "https://manual.example.net/help", Body: "确认校验通过后再恢复文件。"},
	}
	_, blocks, err := inspectReferences("## 操作\n\n- 恢复前检查备份 [1]。\n- 校验通过后恢复 [2]。", sources)
	if err != nil || len(blocks) != 2 {
		t.Fatalf("未得到两个可复核段落: %+v", blocks)
	}
	first := documentProof{Block: 1, Source: 1, Quote: "记录备份完成时间。 恢复前核对归档摘要。"}
	second := documentProof{Block: 2, Source: 2, Quote: "确认校验通过后再恢复文件"}
	if reason, _ := checkDocumentProofs([]documentProof{second, first}, blocks, sources); reason != "" {
		t.Fatal("来源原文与段落匹配")
	}
	if reason, _ := checkDocumentProofs([]documentProof{second, first, first}, blocks, sources); reason != "" {
		t.Fatal("原文有效且覆盖完整时允许同一单元和来源有多条引文")
	}
	for _, test := range []struct {
		name    string
		proofs  []documentProof
		missing bool
	}{
		{"漏核段落", []documentProof{first}, true},
		{"重复证据不能顶替缺项", []documentProof{first, first}, true},
		{"跨来源冒用", []documentProof{first, {Block: 2, Source: 2, Quote: first.Quote}}, false},
		{"未引用来源", []documentProof{first, {Block: 2, Source: 3, Quote: second.Quote}}, false},
		{"虚构原文", []documentProof{first, {Block: 2, Source: 2, Quote: "归档校验可以跳过以节省时间"}}, false},
		{"伪造且缺项", []documentProof{{Block: 1, Source: 1, Quote: "归档校验可以跳过以节省时间"}}, false},
		{"覆盖完整但额外给出虚构原文", []documentProof{first, second, {Block: 1, Source: 1, Quote: "归档校验可以跳过以节省时间"}}, false},
		{"拼接原文", []documentProof{first, {Block: 2, Source: 2, Quote: "确认校验过再恢复文件"}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			reason, missing := checkDocumentProofs(test.proofs, blocks, sources)
			if reason == "" || missing != test.missing {
				t.Fatal("不完整或不可溯源的证据应拒绝")
			}
		})
	}
}
