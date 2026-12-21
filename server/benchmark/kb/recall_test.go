//go:build integration

// Package kb 比较项目中文知识库样本上的证据召回与排序。
package kb

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"cognik/internal/infra/adapter"
	"cognik/internal/rag"

	"github.com/stretchr/testify/require"
)

type evidence struct{ file, marker string }

type recallQuery struct {
	text string
	want []evidence
}

var originalQueries = []recallQuery{
	{"怎么对比容器重启是内存不足还是被外部停止？", []evidence{{"docker-troubleshooting.md", "137 + OOMKilled"}}},
	{"哪些 Docker 镜像和卷占用了磁盘，怎么查看详细占用？", []evidence{{"docker-troubleshooting.md", "docker system df -v"}}},
	{"Pod 的服务没转发到任何后端，怎么检查端点资源？", []evidence{{"kubernetes-debugging.md", "EndpointSlice"}}},
	{"使用延迟绑定的 StorageClass 时，存储声明为什么一直等待？", []evidence{{"kubernetes-debugging.md", "WaitForFirstConsumer"}}},
	{"Linux 机器响应慢，怎么用 iostat 观察设备 I/O？", []evidence{{"linux-performance.md", "iostat -xz"}}},
	{"如何每秒看一次 Linux 的内存、换页和 CPU 概况？", []evidence{{"linux-performance.md", "vmstat 1"}}},
	{"怎样让 DNS 查询逐级跟踪到权威服务器？", []evidence{{"network-diagnosis.md", "dig +trace"}}},
	{"怎样带上 SNI 查看 HTTPS 服务返回的证书链？", []evidence{{"network-diagnosis.md", "-showcerts"}}},
	{"哪个参数控制 PostgreSQL 死元组比例触发自动清理？", []evidence{{"postgresql-tuning.md", "autovacuum_vacuum_scale_factor"}}},
	{"如何收集 PostgreSQL SQL 指纹的聚合执行统计？", []evidence{{"postgresql-tuning.md", "pg_stat_statements"}}},
	{"SSH 只允许密钥认证时哪项配置可以禁用密码？", []evidence{{"security-hardening.md", "PasswordAuthentication no"}}},
	{"如何查看服务端目前对 SSH 登录失败的封禁状态？", []evidence{{"security-hardening.md", "fail2ban-client status sshd"}}},
	{"容器和 Kubernetes Pod 都以 137 退出，两个平台分别怎么确认是否 OOM？", []evidence{
		{"docker-troubleshooting.md", "137 + OOMKilled"}, {"kubernetes-debugging.md", "Last State.Reason"},
	}},
	{"如何配置 Cognik 的 Turbo 模式？", nil},
	{"新增员工如何申请报销？", nil},
	{"如何在 PostgreSQL 配置 MariaDB GTID 复制？", nil},
}

var validationQueries = []recallQuery{
	{"在故障发生后，怎样查看上一次退出的 Pod 实例输出？", []evidence{{"kubernetes-debugging.md", "--previous"}}},
	{"节点镜像盘写满时，节点状态中会出现什么压力标志？", []evidence{{"kubernetes-debugging.md", "DiskPressure"}}},
	{"容器日志怎样追踪最新输出，同时保留最后一百行？", []evidence{{"docker-troubleshooting.md", "--tail 100 -f"}}},
	{"想实时查看哪些函数消耗 CPU 时间，应该运行什么？", []evidence{{"linux-performance.md", "perf top"}}},
	{"如何接到正在运行的 Linux 进程上查看它的系统调用？", []evidence{{"linux-performance.md", "strace -p"}}},
	{"DNS 服务应答过慢时，怎么让诊断命令输出查询用时？", []evidence{{"network-diagnosis.md", "+stats"}}},
	{"频繁的强制检查点引起写入抖动，怎么判断 WAL 容量限制过低？", []evidence{{"postgresql-tuning.md", "checkpoints_req"}}},
	{"数据库连接很多时，怎么复用后台连接而降低额外内存开销？", []evidence{{"postgresql-tuning.md", "PgBouncer"}}},
	{"如何确认本机审计服务已加载了哪些规则？", []evidence{{"security-hardening.md", "auditctl -l"}}},
	{"如何在 Redis 中启用跨区域故障转移来复制缓存？", nil},
}

type recallStats struct{ recall5, recall10, mrr float64 }

type recallDocument struct{ file, markdown string }

func TestOperationalRecall(t *testing.T) {
	files := []string{
		"docker-troubleshooting.md", "kubernetes-debugging.md", "linux-performance.md",
		"network-diagnosis.md", "postgresql-tuning.md", "security-hardening.md",
	}
	var sources []recallDocument
	for _, file := range files {
		markdown, err := os.ReadFile(filepath.Join("../../../test/docs", file))
		require.NoError(t, err)
		sources = append(sources, recallDocument{file, string(markdown)})
	}
	runRecall(t, sources, originalQueries, validationQueries)
}

// runRecall 在相同分块、候选和充分性阈值下比较召回路径。
func runRecall(t *testing.T, sources []recallDocument, original, validation []recallQuery) {
	t.Helper()
	embeddingModel, rerankModel := os.Getenv("TEST_KB_EMBED_MODEL"), os.Getenv("TEST_RERANK_MODEL")
	if embeddingModel == "" || rerankModel == "" {
		t.Skip("需要指定本地 TEST_KB_EMBED_MODEL 和 TEST_RERANK_MODEL")
	}
	for _, path := range []string{embeddingModel, rerankModel} {
		require.True(t, filepath.IsAbs(path), "模型目录应为绝对路径")
		require.DirExists(t, path)
	}
	t.Setenv("HF_HUB_OFFLINE", "1")
	t.Setenv("RERANK_MODEL", rerankModel)
	t.Setenv("RERANK_DEVICE", "cpu")
	python := os.Getenv("TEST_RERANK_PYTHON")
	if python == "" {
		python = "python"
	}
	reranker := adapter.NewSubprocessReranker(python, "../../rerank_server.py")
	require.NotNil(t, reranker)
	t.Cleanup(func() { require.NoError(t, reranker.Close()) })
	segmenter := rag.NewGseSegmenter()
	require.True(t, segmenter.Loaded())
	t.Cleanup(segmenter.Close)

	var files []string
	chunker := rag.NewChunker(500, 100)
	var docs []rag.BM25Document
	var texts []string
	for article, source := range sources {
		files = append(files, source.file)
		title, _, _ := strings.Cut(source.markdown, "\n")
		for _, chunk := range chunker.Split(source.markdown) {
			docs = append(docs, rag.BM25Document{ChunkID: int64(len(docs) + 1), ArticleID: int64(article + 1),
				Title: strings.TrimSpace(strings.TrimPrefix(title, "#")), Content: chunk})
			texts = append(texts, chunk)
		}
	}
	bm25 := rag.NewBM25Retriever(segmenter, 0)
	bm25.BuildIndex(1, docs)
	queries := append(slices.Clone(original), validation...)
	for _, query := range queries {
		texts = append(texts, "为这个句子生成表示以用于检索相关文章："+query.text)
	}
	vectors := encodeCorpus(t, python, embeddingModel, texts)
	t.Logf("语料 %d 篇、%d 分块；%d 条查询", len(files), len(docs), len(queries))

	const pool = 30
	var scores [2][4]recallStats
	var answered [2]int
	var noAnswer, falseStrong, scored int
	var durations []time.Duration
	evaluator := rag.NewThresholdEvaluator(0.4, 0.7)
	for queryIdx, query := range queries {
		keyword, err := bm25.Retrieve(t.Context(), query.text, 1, pool)
		require.NoError(t, err)
		vector := make([]rag.RetrievalResult, len(docs))
		queryVector := vectors[len(docs)+queryIdx]
		for i, doc := range docs {
			var score float64
			for j, v := range vectors[i] {
				score += v * queryVector[j]
			}
			vector[i] = rag.RetrievalResult{ChunkID: doc.ChunkID, ArticleID: doc.ArticleID, Content: doc.Content, Score: score}
		}
		slices.SortStableFunc(vector, func(a, b rag.RetrievalResult) int { return cmp.Compare(b.Score, a.Score) })
		vector = vector[:min(pool, len(vector))]
		fused := rag.HybridFuseDistinct(vector, keyword, pool)
		started := time.Now()
		ranked, err := rag.Rerank(t.Context(), reranker, query.text, fused)
		require.NoError(t, err)
		require.NotEmpty(t, ranked)
		if ranked[0].RerankScore == nil {
			require.Equal(t, fused, ranked, "跳过时保留原候选顺序")
		} else {
			scored++
		}
		if queryIdx > 0 {
			durations = append(durations, time.Since(started))
		}
		if len(query.want) == 0 {
			noAnswer++
			verdict, err := evaluator.Evaluate(t.Context(), query.text, ranked)
			require.NoError(t, err)
			if verdict.Sufficient {
				falseStrong++
			}
			continue
		}
		set := 0
		if queryIdx >= len(original) {
			set = 1
		}
		answered[set]++
		for _, expected := range query.want {
			require.True(t, slices.ContainsFunc(docs, func(doc rag.BM25Document) bool {
				return files[doc.ArticleID-1] == expected.file && strings.Contains(doc.Content, expected.marker)
			}), "缺少标注证据：%s", expected.marker)
		}
		for i, results := range [][]rag.RetrievalResult{keyword, vector, fused, ranked} {
			scores[set][i].record(results, query.want, files)
		}
	}
	for set, label := range []string{"原问题", "复测问题"} {
		if answered[set] == 0 {
			continue
		}
		for i, name := range []string{"BM25", "向量", "混合", "混合重排"} {
			s := scores[set][i]
			t.Logf("%s %s Recall@5=%.3f Recall@10=%.3f MRR@10=%.3f", label, name,
				s.recall5/float64(answered[set]), s.recall10/float64(answered[set]), s.mrr/float64(answered[set]))
		}
	}
	slices.Sort(durations)
	t.Logf("实际评分=%d/%d；无答案误判充分=%d/%d；排除首条后重排阶段 p50=%s p95=%s",
		scored, len(queries), falseStrong, noAnswer,
		durations[(len(durations)-1)/2], durations[(len(durations)*95+99)/100-1])
}

// record 按证据标签计覆盖率，同一证据出现在相邻分块时只计一次。
func (s *recallStats) record(results []rag.RetrievalResult, want []evidence, files []string) {
	hits5, hits10 := make(map[evidence]bool), make(map[evidence]bool)
	rank := 0
	for k, result := range results[:min(10, len(results))] {
		for _, expected := range want {
			if files[result.ArticleID-1] != expected.file || !strings.Contains(result.Content, expected.marker) {
				continue
			}
			hits10[expected] = true
			if k < 5 {
				hits5[expected] = true
			}
			if rank == 0 {
				rank = k + 1
			}
		}
	}
	s.recall5 += float64(len(hits5)) / float64(len(want))
	s.recall10 += float64(len(hits10)) / float64(len(want))
	if rank > 0 {
		s.mrr += 1 / float64(rank)
	}
}

// encodeCorpus 对固定语料批量生成归一化向量，避免网络延迟干扰排序对照。
func encodeCorpus(t *testing.T, python, model string, texts []string) [][]float64 {
	t.Helper()
	input, err := json.Marshal(texts)
	require.NoError(t, err)
	const script = `
import json, sys
from sentence_transformers import SentenceTransformer
model = SentenceTransformer(sys.argv[1], device="cpu", local_files_only=True)
vectors = model.encode(json.load(sys.stdin), normalize_embeddings=True, show_progress_bar=False)
json.dump(vectors.tolist(), sys.stdout)
`
	cmd := exec.CommandContext(t.Context(), python, "-c", script, model)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
	raw, err := cmd.Output()
	if failure, ok := err.(*exec.ExitError); ok {
		t.Fatalf("本地向量化失败：%v：%s", err, failure.Stderr)
	}
	require.NoError(t, err)
	var vectors [][]float64
	require.NoError(t, json.Unmarshal(raw, &vectors))
	require.Len(t, vectors, len(texts))
	require.NotEmpty(t, vectors[0])
	for _, vector := range vectors {
		require.Len(t, vector, len(vectors[0]))
	}
	return vectors
}
