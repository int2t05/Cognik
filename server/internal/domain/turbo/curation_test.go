// 验证复核失败能区分超时和上游状态，且错误信息不包含供应商正文。
package turbo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/agent/llm"

	"github.com/stretchr/testify/require"
)

func TestAssessDocumentReportsSafeProviderFailures(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "上游响应中的内部内容", http.StatusTooManyRequests)
	}))
	defer provider.Close()
	client := llm.NewChatModel(llm.ChatModelConfig{BaseURL: provider.URL, Model: "fixture"})

	_, err := assessDocument(t.Context(), client, "核对方法", "", nil, nil, reviewRevised)
	require.EqualError(t, err, "复核模型返回 HTTP 429")

	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = assessDocument(ctx, client, "核对方法", "", nil, nil, reviewRevised)
	require.EqualError(t, err, "复核模型请求超时")
}

func TestDocumentOptionProofs(t *testing.T) {
	sources := []ResearchSource{{Body: "git status -sb shows branch. git status -s shows short output."}, {Body: "git --version prints the version."}}
	blocks := []citedBlock{{Number: 1, Text: "执行 git status -s", Sources: []int{1}}, {Number: 2, Text: "运行 git --version", Sources: []int{2}}}
	proofs := []documentProof{{Block: 1, Source: 1, Quote: "git status -sb shows branch."}, {Block: 2, Source: 2, Quote: sources[1].Body}}
	check := func(valid bool) {
		t.Helper()
		reason, missing := checkDocumentProofs(proofs, blocks, sources)
		if valid {
			require.Empty(t, reason)
		} else {
			require.Contains(t, reason, "命令选项")
		}
		require.False(t, missing)
	}
	check(false)
	proofs[0].Quote = "status -s"
	sources[0].Body = "git status -sb shows branch."
	check(false)
	sources[0].Body += " git status -s shows short output."
	proofs[0].Quote = "git status -s shows short output."
	check(true)
	blocks[0].Text += " --version"
	check(false)
	blocks[0].Text = "git status -S"
	check(false)
	blocks[0].Text = "git status -s --invented"
	check(false)
}

func TestDocumentOptionValues(t *testing.T) {
	const body = "run app --port=8080 --release=v2.10 --cache false --mode=read-only -n 12 --name='east hall'"
	for _, tc := range []struct {
		claim, quote string
		valid        bool
	}{
		{"--port=80", body, false},
		{"--name='west hall'", body, false},
		{"--name='east hall'", body, true},
		{"--release=v2.1", body, false},
		{"--cache true", body, false},
		{"--mode=read", body, false},
		{"-n 1", body, false},
		{"--port=8080", "run app --port", false},
		{"--port=80", "run app --port=80", false},
		{"--port=8080 --cache false -n 12", body, true},
		{"--release=v2.10 --mode=read-only", body, true},
		{"使用 --port 参数", body, true},
	} {
		reason, _ := checkDocumentProofs([]documentProof{{Block: 1, Source: 1, Quote: tc.quote}},
			[]citedBlock{{Number: 1, Text: tc.claim, Sources: []int{1}}}, []ResearchSource{{Body: body}})
		require.Equal(t, tc.valid, reason == "", tc.claim)
	}
}

func TestReviewRejectionUsesOnlyKnownReasons(t *testing.T) {
	approved := false
	for _, sample := range []struct{ input, want string }{
		{"unsupported", "结论缺少来源支持"},
		{"contradicted", "结论与来源矛盾"},
		{"source_conflict", "来源之间存在未解决的冲突"},
		{"incomplete", "缺少复用所需的条件或步骤"},
		{"privacy", "包含不宜发布的信息"},
		{"模型任意返回的文字", "未通过模型复核"},
		{"", "未通过模型复核"},
	} {
		verdict := documentVerdict{Approved: &approved, Reason: sample.input}
		reason, missing := reviewRejection(verdict, nil, nil)
		require.Equal(t, sample.want, reason)
		require.False(t, missing)
	}
}

// 复核输出自相矛盾时按来源冲突处理。
func TestConflictBlocksInconsistentApproval(t *testing.T) {
	approved := true
	v := documentVerdict{Approved: &approved, Reason: "source_conflict", RevisedBody: "选择其中一种说法"}
	reason, missing := reviewRejection(v, nil, nil)
	require.Equal(t, "来源之间存在未解决的冲突", reason)
	require.False(t, missing)
	require.False(t, v.canRepair())
}

// 同时给出通过与拒绝原因时，完整引文也不能绕过复核。
func TestApprovalWithRejectionReason(t *testing.T) {
	approved := true
	const quote = "星屿展厅普通展品最长可借三十一天"
	for _, code := range []string{"privacy", "off_topic", "unsupported", "incomplete", "contradicted", " source_conflict ", "未知原因"} {
		v := documentVerdict{Approved: &approved, Reason: code, Proofs: []documentProof{{Block: 1, Source: 1, Quote: quote}}}
		reason, missing := reviewRejection(v, []citedBlock{{Number: 1, Sources: []int{1}}}, []ResearchSource{{Body: quote}})
		require.NotEmpty(t, reason, code)
		require.NotContains(t, reason, "未知原因")
		require.False(t, missing)
		require.False(t, v.canRepair())
	}
}

func TestCuratorRepairRequiresIndependentProofs(t *testing.T) {
	const original = "恢复时可跳过校验 [1]，随后登记本次恢复日期 [2]。"
	const revised = "恢复前核对归档校验和 [1]，完成后登记本次恢复日期 [2]。"
	sources := []ResearchSource{
		{URL: "https://docs.example.org/guide", Body: "执行恢复前需要核对归档校验和。"},
		{URL: "https://manual.example.net/help", Body: "完成恢复后需要登记本次恢复日期。"},
	}
	evidence, err := json.Marshal(sources)
	require.NoError(t, err)
	refs, err := referenceBlock(original, sources)
	require.NoError(t, err)
	originalContent := original + referenceHeading + refs
	for _, sample := range []struct {
		name, reason, quote, rejection string
		calls                          int32
	}{
		{"证据核对通过", "contradicted", "执行恢复前需要核对归档校验和", "", 2},
		{"改写仍包含伪造引文", "unsupported", "无需核对归档也能完成一次恢复", "改写稿引文无法逐项回查到来源原文", 2},
		{"来源冲突不能由改写消除", "source_conflict", "执行恢复前需要核对归档校验和", "原稿来源之间存在未解决的冲突", 1},
		{"隐私拒绝不能自动改写", "privacy", "执行恢复前需要核对归档校验和", "原稿包含不宜发布的信息", 1},
	} {
		t.Run(sample.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var input struct{ Messages []llm.Message }
				if json.NewDecoder(req.Body).Decode(&input) != nil || len(input.Messages) != 2 || !strings.Contains(input.Messages[1].Content, "恢复时如何核对归档？") {
					http.Error(w, "复核必须包含工单问题", http.StatusBadRequest)
					return
				}
				verdict := map[string]any{"approved": false, "reason": sample.reason, "revised_body": revised}
				if calls.Add(1) == 2 {
					verdict = map[string]any{"approved": true, "proofs": []documentProof{
						{Block: 1, Source: 1, Quote: sample.quote},
						{Block: 1, Source: 2, Quote: "完成恢复后需要登记本次恢复日期"},
					}}
				}
				payload, _ := json.Marshal(verdict)
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
					map[string]any{"message": map[string]string{"content": string(payload)}},
				}})
			}))
			defer server.Close()
			provider := llm.NewChatModel(llm.ChatModelConfig{BaseURL: server.URL, Model: "fixture"})
			curator := &Curator{model: func() *llm.ChatModel { return provider }}
			decision, err := curator.verify(t.Context(), "恢复时如何核对归档？", originalContent, evidence)
			require.NoError(t, err)
			require.Equal(t, sample.rejection, decision.rejection)
			require.Equal(t, sample.calls, calls.Load())
			if sample.rejection == "" {
				require.Equal(t, revised+referenceHeading+refs, decision.content)
			} else {
				require.Equal(t, originalContent, decision.content)
			}
		})
	}
}

func TestCuratorRetriesOnlyAnIncompleteProofList(t *testing.T) {
	const body = "先核对归档校验和 [1]，完成后登记恢复日期 [2]。"
	sources := []ResearchSource{
		{URL: "https://docs.example.org/guide", Body: "执行恢复前需要核对归档校验和。"},
		{URL: "https://manual.example.net/help", Body: "完成恢复后需要登记本次恢复日期。"},
	}
	refs, err := referenceBlock(body, sources)
	require.NoError(t, err)
	evidence, err := json.Marshal(sources)
	require.NoError(t, err)
	content := body + referenceHeading + refs
	for _, sample := range []struct {
		name, quote, retryQuote, rejection string
		calls                              int32
	}{
		{"补证成功", "执行恢复前需要核对归档校验和", "完成恢复后需要登记本次恢复日期", "", 2},
		{"补证包含不可回查的原文", "执行恢复前需要核对归档校验和", "登记任何过去日期均可完成恢复", "原稿补证后引文无法逐项回查到来源原文", 2},
		{"缺项同时含不可回查的原文", "无需核对归档校验和也可以执行恢复", "", "原稿引文无法逐项回查到来源原文", 1},
	} {
		t.Run(sample.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var input struct {
					Messages []llm.Message
				}
				if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Messages) < 2 {
					http.Error(w, "复核请求格式无效", http.StatusBadRequest)
					return
				}
				proofs := []documentProof{{Block: 1, Source: 1, Quote: sample.quote}}
				if calls.Add(1) == 2 {
					if !strings.Contains(input.Messages[0].Content, "重新复核同一原稿") || !strings.HasPrefix(input.Messages[1].Content, body) || !strings.Contains(input.Messages[1].Content, "恢复时如何核对归档？") {
						http.Error(w, "补证请求未复核原稿", http.StatusBadRequest)
						return
					}
					proofs = append(proofs, documentProof{Block: 1, Source: 2, Quote: sample.retryQuote})
				}
				verdict, _ := json.Marshal(map[string]any{"approved": true, "proofs": proofs, "revised_body": "应忽略的改写"})
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
					map[string]any{"message": map[string]string{"content": string(verdict)}},
				}})
			}))
			defer server.Close()
			provider := llm.NewChatModel(llm.ChatModelConfig{BaseURL: server.URL, Model: "fixture"})
			curator := &Curator{model: func() *llm.ChatModel { return provider }}
			decision, err := curator.verify(t.Context(), "恢复时如何核对归档？", content, evidence)
			require.NoError(t, err)
			require.Equal(t, sample.rejection, decision.rejection)
			require.Equal(t, sample.calls, calls.Load())
			require.Equal(t, content, decision.content)
		})
	}
}

// TestCuratorRejectsUnrelatedDraft 两段真实引文不能替代对工单原题的回答。
func TestCuratorRejectsUnrelatedDraft(t *testing.T) {
	const question = "如何查看已安装的 Git 版本？"
	const body = "按照展柜顺序排列展签 [1]，再核对展签的标题和尺寸 [2]。"
	sources := []ResearchSource{{URL: "https://docs.example.org/guide", Body: "按照展柜顺序排列展签"}, {URL: "https://help.example.net/guide", Body: "再核对展签的标题和尺寸"}}
	refs, err := referenceBlock(body, sources)
	require.NoError(t, err)
	evidence, err := json.Marshal(sources)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []llm.Message }
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) != 2 {
			http.Error(w, "bad request", 400)
			return
		}
		reply := `{"approved":true,"proofs":[{"block":1,"source":1,"quote":"按照展柜顺序排列展签"},{"block":1,"source":2,"quote":"再核对展签的标题和尺寸"}]}`
		if strings.Contains(req.Messages[1].Content, question) {
			reply = `{"approved":false,"reason":"off_topic"}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": reply}}}})
	}))
	defer server.Close()
	provider := llm.NewChatModel(llm.ChatModelConfig{BaseURL: server.URL, Model: "fixture"})
	curator := &Curator{model: func() *llm.ChatModel { return provider }}
	decision, err := curator.verify(t.Context(), question, body+referenceHeading+refs, evidence)
	require.NoError(t, err)
	require.Equal(t, "原稿未回答工单问题", decision.rejection)
}
