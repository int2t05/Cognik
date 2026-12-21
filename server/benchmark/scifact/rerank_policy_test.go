//go:build integration

// 本地固定候选评估，比较重排策略的排序质量、调用量和充分性判定。
package scifact

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"cognik/internal/infra/adapter"
	"cognik/internal/rag"

	"github.com/stretchr/testify/require"
)

type rerankCase struct {
	name, query, relevant, near, unrelated string
	vectorOrder, bm25Order                 [3]int
}

// 每条查询只有一个能直接回答的分块。候选名次固定，以隔离重排层。
var rerankCases = []rerankCase{
	{"en-backup", "How do I verify the backup before restoring?", "Verify the archive checksum before restoring data.", "Run the scheduled backup every night and record the file name.", "Unsubscribe from the weekly email digest.", [3]int{2, 1, 3}, [3]int{2, 1, 3}},
	{"en-sessions", "What happens to existing sessions when I change my password?", "Changing your password revokes every existing session. Sign in again on each device.", "To change your password, open Account Settings and enter the current one.", "Filter archived tickets by status.", [3]int{2, 1, 3}, [3]int{1, 2, 3}},
	{"en-ticket", "Can a withdrawn ticket close automatically?", "Withdrawn tickets are excluded from automatic closing.", "Unanswered active tickets close automatically after the deadline.", "Use a separate folder for private notes.", [3]int{1, 2, 3}, [3]int{1, 2, 3}},
	{"en-files", "Can a guest download a private attachment?", "Private attachment downloads require an authenticated account with access to the parent item.", "Public images can be displayed without logging in.", "Use a checksum to verify database backups.", [3]int{2, 1, 3}, [3]int{2, 1, 3}},
	{"en-index", "When does a published article appear in search?", "Search only returns published articles after their indexing job has completed.", "Drafts can be edited before review and publication.", "The alert threshold is set by the operator.", [3]int{1, 2, 3}, [3]int{1, 2, 3}},
	{"en-memory", "Is my conversation memory shared with another account?", "Conversation memory is isolated by account. Other accounts cannot read it.", "A user's global memory can be recalled across that user's conversations.", "The system configuration page uses role permissions.", [3]int{1, 2, 3}, [3]int{2, 1, 3}},
	{"zh-backup", "恢复备份前应该检查什么？", "恢复数据之前先核对备份归档的校验和，确认归档未损坏。", "每日备份任务完成后记录生成的文件名。", "站内消息支持按未读筛选。", [3]int{2, 1, 3}, [3]int{2, 1, 3}},
	{"zh-sessions", "改密码后旧登录还有效吗？", "改密会撤销这个账号的全部登录会话，各设备需要重新登录。", "在账号设置中输入旧密码和新密码即可修改密码。", "工单可以按创建时间排序。", [3]int{2, 1, 3}, [3]int{1, 2, 3}},
	{"zh-ticket", "已经撤回的工单还会自动关闭吗？", "自动关闭任务跳过已撤回的工单。", "尚未撤回的超时工单按规则自动关闭。", "已发布文档保留此前的索引记录。", [3]int{1, 2, 3}, [3]int{1, 2, 3}},
	{"zh-files", "访客能下载私有附件吗？", "私有附件只允许已登录且有权访问关联条目的用户下载。", "公开图片可以在未登录时正常查看。", "文档上传后会异步建立索引。", [3]int{2, 1, 3}, [3]int{2, 1, 3}},
	{"zh-index", "文档发布后什么时候能搜到？", "文档发布且索引完成后才会被检索召回。", "送审前仍可以修改文档草稿。", "复盘结果写入账户的长期记忆。", [3]int{1, 2, 3}, [3]int{1, 2, 3}},
	{"zh-memory", "另一个账号可以读到我的对话记忆吗？", "对话记忆按账号隔离，其他账号无法读取。", "同一个账号的全局记忆可以跨会话使用。", "系统看板显示今日提问次数。", [3]int{1, 2, 3}, [3]int{2, 1, 3}},
}

type rerankPolicyMetrics struct {
	top1, calls, strongMisses int
	mrr                       float64
	verdicts                  map[rag.VerdictLevel]int
}

func (m *rerankPolicyMetrics) observe(t *testing.T, query string, ranked []rag.RetrievalResult, called bool, evaluator *rag.ThresholdEvaluator) {
	t.Helper()
	if called {
		m.calls++
	}
	if ranked[0].ArticleID == 1 {
		m.top1++
	}
	ids := make([]int64, 0, len(ranked))
	for _, result := range ranked {
		ids = append(ids, result.ArticleID)
	}
	m.mrr += ReciprocalRank(ids, map[int64]bool{1: true})
	verdict, err := evaluator.Evaluate(t.Context(), query, ranked)
	require.NoError(t, err)
	m.verdicts[verdict.Level]++
	if verdict.Level == rag.VerdictStrong && ranked[0].ArticleID != 1 {
		m.strongMisses++
	}
}

func TestBenchmarkRerankPolicies(t *testing.T) {
	model := os.Getenv("TEST_RERANK_MODEL")
	if model == "" {
		t.Skip("需要指定本地模型目录 TEST_RERANK_MODEL")
	}
	modelPath, err := filepath.Abs(model)
	require.NoError(t, err)
	require.DirExists(t, modelPath)
	t.Setenv("RERANK_MODEL", modelPath)
	t.Setenv("RERANK_DEVICE", "cpu")
	t.Setenv("HF_HUB_OFFLINE", "1")
	python := os.Getenv("TEST_RERANK_PYTHON")
	if python == "" {
		python = "python"
	}
	reranker := adapter.NewSubprocessReranker(python, "../../rerank_server.py")
	require.NotNil(t, reranker)
	t.Cleanup(func() { require.NoError(t, reranker.Close()) })
	evaluator := rag.NewThresholdEvaluator(0.4, 0.7)
	all, concordant, none := rerankPolicyMetrics{verdicts: make(map[rag.VerdictLevel]int)},
		rerankPolicyMetrics{verdicts: make(map[rag.VerdictLevel]int)},
		rerankPolicyMetrics{verdicts: make(map[rag.VerdictLevel]int)}
	var durations []time.Duration
	for _, sample := range rerankCases {
		headings := [3]string{sample.relevant, sample.near, sample.unrelated}
		results := func(order [3]int) []rag.RetrievalResult {
			var out []rag.RetrievalResult
			for _, id := range order {
				out = append(out, rag.RetrievalResult{ChunkID: int64(id), ArticleID: int64(id), Content: headings[id-1]})
			}
			return out
		}
		fused := rag.HybridFuse(results(sample.vectorOrder), results(sample.bm25Order), 3)
		started := time.Now()
		ranked, err := rag.Rerank(t.Context(), reranker, sample.query, fused)
		require.NoError(t, err, sample.name)
		require.NotEmpty(t, ranked)
		scored := ranked[0].RerankScore != nil
		if scored {
			elapsed := time.Since(started)
			if all.calls > 0 {
				durations = append(durations, elapsed)
			}
		}
		agree := sample.vectorOrder[0] == sample.bm25Order[0]
		all.observe(t, sample.query, ranked, scored, evaluator)
		none.observe(t, sample.query, fused, false, evaluator)
		if agree {
			concordant.observe(t, sample.query, fused, false, evaluator)
		} else {
			concordant.observe(t, sample.query, ranked, scored, evaluator)
		}
		t.Logf("%s：两路首位一致=%t，融合首位=%d，重排首位=%d", sample.name, agree, fused[0].ArticleID, ranked[0].ArticleID)
	}
	for i, policy := range []struct {
		name string
		rerankPolicyMetrics
	}{
		{"尝试重排", all}, {"两路首位一致时跳过", concordant}, {"全部跳过", none},
	} {
		t.Logf("%d. %s：Recall@1=%d/%d MRR=%.3f 重排调用=%d strong=%d ambiguous=%d weak=%d strong时首位未命中=%d",
			i+1, policy.name, policy.top1, len(rerankCases), policy.mrr/float64(len(rerankCases)), policy.calls,
			policy.verdicts[rag.VerdictStrong], policy.verdicts[rag.VerdictAmbiguous], policy.verdicts[rag.VerdictWeak], policy.strongMisses)
	}
	if len(durations) > 0 {
		slices.Sort(durations)
		t.Logf("排除首次评分后的重排耗时：p50=%s p95=%s", durations[(len(durations)-1)/2], durations[(len(durations)*95+99)/100-1])
	}
}
