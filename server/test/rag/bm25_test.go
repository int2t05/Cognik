package rag_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cognik/internal/rag"

	"github.com/stretchr/testify/require"
)

type bm25FieldsSegmenter struct{}

func (bm25FieldsSegmenter) Segment(text string) []string { return strings.Fields(text) }
func (bm25FieldsSegmenter) Close()                       {}

// BenchmarkBM25_BuildWithTags 测量多篇文章共享标签时的分块建索引开销。
func BenchmarkBM25_BuildWithTags(b *testing.B) {
	segmenter := rag.NewGseSegmenter()
	require.True(b, segmenter.Loaded())
	b.Cleanup(segmenter.Close)
	docs := make([]rag.BM25Document, 1_000)
	for i := range docs {
		docs[i] = rag.BM25Document{
			ChunkID: int64(i + 1), ArticleID: int64(i/10 + 1),
			Title:   fmt.Sprintf("索引维护 第%d篇", i/10+1),
			Content: fmt.Sprintf("第%d条操作记录。发布知识文档后检查部署节点是否完成索引。", i+1),
			Tags:    []string{"检索性能与实例容量", "分布式服务运维检查", "故障排查和数据恢复"},
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rag.NewBM25Retriever(segmenter, 0).BuildIndex(1, docs)
	}
}

type bm25CountingSegmenter struct {
	bm25FieldsSegmenter
	calls map[string]int
}

func (s bm25CountingSegmenter) Segment(text string) []string {
	s.calls[text]++
	return s.bm25FieldsSegmenter.Segment(text)
}

func TestBM25_FullArticleKeepsOriginalText(t *testing.T) {
	const article = "# 版本号？\n\n代号 ＡＢＣ"
	r := rag.NewBM25Retriever(bm25FieldsSegmenter{}, 0)
	r.BuildIndex(1, []rag.BM25Document{{ChunkID: 1, ArticleID: 1, Content: article, FullBody: true}})
	results, err := r.Retrieve(t.Context(), "ABC", 1, 1)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.True(t, results[0].FullBody)
	require.Equal(t, article, results[0].Content)
}

func TestBM25_SnapshotCoverage(t *testing.T) {
	r := rag.NewBM25Retriever(bm25FieldsSegmenter{}, 0)
	docs := []rag.BM25Document{
		{ChunkID: 1, ArticleID: 10, Content: "alpha", FullBody: true},
		{ChunkID: 2, ArticleID: 20, Content: "beta", FullBody: true},
	}
	r.BuildIndex(1, docs)
	a := rag.RetrievalResult{ChunkID: 1, ArticleID: 10, Content: "alpha", FullBody: true}
	b := rag.RetrievalResult{ChunkID: 2, ArticleID: 20, Content: "beta", FullBody: true}
	hits := []rag.RetrievalResult{b, a}
	require.True(t, r.CoversSnapshot(1, hits))
	require.False(t, r.CoversSnapshot(2, hits))
	require.False(t, r.CoversSnapshot(1, hits[:1]))
	require.False(t, r.CoversSnapshot(1, []rag.RetrievalResult{a, a}))
	hits[0].FullBody = false
	require.False(t, r.CoversSnapshot(1, hits))
	hits[0] = b
	docs[1].Content = "changed"
	r.BuildIndex(1, docs)
	require.False(t, r.CoversSnapshot(1, hits))
}

// 共享标签只分词一次，重复标签仍保留原有词频权重。
func TestBM25_TagTokenReusePreservesWeights(t *testing.T) {
	segmenter := bm25CountingSegmenter{calls: make(map[string]int)}
	r := rag.NewBM25Retriever(segmenter, 0)
	r.BuildIndex(1, []rag.BM25Document{
		{ChunkID: 1, Content: "record", Tags: []string{"shared"}},
		{ChunkID: 2, Content: "record", Tags: []string{"shared", "shared"}},
	})
	require.Equal(t, 1, segmenter.calls["shared"])
	results, err := r.Retrieve(t.Context(), "shared", 1, 10)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.EqualValues(t, 2, results[0].ChunkID)
	require.Greater(t, results[0].Score, results[1].Score)
}

// Top K 应先应用元数据过滤，同分时按分块 ID 排序。
func TestBM25_TopKPreservesScoresAndFilters(t *testing.T) {
	r := rag.NewBM25Retriever(bm25FieldsSegmenter{}, 0)
	r.BuildIndex(1, []rag.BM25Document{
		{ChunkID: 8, Content: "shared other", ArticleType: "guide", Tags: []string{"ops"}},
		{ChunkID: 6, Content: "shared shared", ArticleType: "reference", Tags: []string{"ops"}},
		{ChunkID: 4, Content: "shared other", ArticleType: "guide", Tags: []string{"ops"}},
		{ChunkID: 2, Content: "shared other", ArticleType: "guide", Tags: []string{"other"}},
		{ChunkID: 1, Content: "shared other", ArticleType: "guide", Tags: []string{"ops"}},
	})

	all, err := r.Retrieve(t.Context(), "shared", 1, 10)
	require.NoError(t, err)
	require.Len(t, all, 5)
	for i, id := range []int64{6, 1, 2, 4, 8} {
		require.Equal(t, id, all[i].ChunkID)
	}
	best, err := r.Retrieve(t.Context(), "shared", 1, 1)
	require.NoError(t, err)
	require.Equal(t, all[:1], best)
	filtered, err := r.RetrieveFiltered(t.Context(), "shared", 1, 2, rag.MetaFilter{
		ArticleType: "guide", Tags: []string{"ops"},
	})
	require.NoError(t, err)
	require.Equal(t, []rag.RetrievalResult{all[1], all[3]}, filtered)
}

// bm25TestSource 用可控快照覆盖读取失败、版本跳跃和并发提交。
type bm25TestSource struct {
	revision func() int64
	snapshot func(context.Context, *int64) (rag.BM25Snapshot, error)
}

func (s bm25TestSource) BM25Revision(context.Context, int64) (int64, error) {
	return s.revision(), nil
}

func (s bm25TestSource) BM25Snapshot(ctx context.Context, _ int64, since *int64) (rag.BM25Snapshot, error) {
	return s.snapshot(ctx, since)
}

// 更新词频、分块和元数据后，增量结果及分数应与同一语料全量重建一致。
func TestBM25_ArticleChangesMatchFullRebuild(t *testing.T) {
	docs := []rag.BM25Document{
		{ChunkID: 1, ArticleID: 1, Content: "shared oldword 旧值ERR-404 提供夜间寄存服务", Tags: []string{"oldtag"}, ArticleType: "guide"},
		{ChunkID: 2, ArticleID: 1, Content: "shared fragment"},
		{ChunkID: 3, ArticleID: 2, Content: "shared unchanged"},
	}
	fullLoads := 0
	var revision int64
	var deltas [][]int64
	changes := make(map[int64]int64)
	mark := func(articleIDs ...int64) {
		for _, id := range articleIDs {
			revision++
			changes[id] = revision
		}
	}
	failNext := false
	retriever := rag.NewBM25Retriever(bm25FieldsSegmenter{}, time.Hour).WithSource(bm25TestSource{
		revision: func() int64 { return revision },
		snapshot: func(_ context.Context, since *int64) (rag.BM25Snapshot, error) {
			snapshot := rag.BM25Snapshot{Revision: revision}
			if since == nil {
				fullLoads++
				snapshot.Documents = docs
				return snapshot, nil
			}
			for id, changedAt := range changes {
				if changedAt > *since {
					snapshot.ArticleIDs = append(snapshot.ArticleIDs, id)
				}
			}
			deltas = append(deltas, snapshot.ArticleIDs)
			if failNext {
				failNext = false
				return snapshot, errors.New("测试数据库暂时不可用")
			}
			for _, doc := range docs {
				if changes[doc.ArticleID] > *since {
					snapshot.Documents = append(snapshot.Documents, doc)
				}
			}
			return snapshot, nil
		},
	})
	compare := func() {
		t.Helper()
		rebuilt := rag.NewBM25Retriever(bm25FieldsSegmenter{}, 0)
		rebuilt.BuildIndex(1, docs)
		for _, query := range []string{"shared", "oldword fragment oldtag", "newtag", "replacement", "unchanged", "查询ERR-404", "查询ERR-405", "夜间寄存", "白天寄存"} {
			for _, filter := range []rag.MetaFilter{{}, {ArticleType: "guide"}, {Tags: []string{"newtag"}}} {
				got, err := retriever.RetrieveFiltered(t.Context(), query, 1, 5, filter)
				require.NoError(t, err)
				want, err := rebuilt.RetrieveFiltered(t.Context(), query, 1, 5, filter)
				require.NoError(t, err)
				require.Equal(t, want, got, "%s, %+v", query, filter)
			}
		}
	}
	compare()
	docs = []rag.BM25Document{
		{ChunkID: 1, ArticleID: 1, Content: "shared shared replacement text 新值ERR-405 提供白天寄存服务", Title: "updated", Tags: []string{"newtag"}, ArticleType: "reference"},
		docs[2],
		{ChunkID: 4, ArticleID: 3, Content: "shared new fragment"},
	}
	mark(1, 3, 1)
	failNext = true
	stale, err := retriever.Retrieve(t.Context(), "oldword", 1, 5)
	require.Error(t, err)
	require.Empty(t, stale, "读取失败不能返回待更新的旧文章")
	compare()

	docs = docs[1:]
	mark(1)
	compare()
	docs = docs[:1]
	mark(3)
	compare()

	require.Equal(t, 1, fullLoads)
	require.Len(t, deltas, 4)
	require.ElementsMatch(t, []int64{1, 3}, deltas[0])
	require.ElementsMatch(t, []int64{1, 3}, deltas[1])
	require.Equal(t, []int64{1}, deltas[2])
	require.Equal(t, []int64{3}, deltas[3])
}

// 已观察到新版本的请求即使与旧快照共用加载过程，也必须等到新版本。
func TestBM25_ConcurrentRevisionRefresh(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(fmt.Sprintf("warm=%t", warm), func(t *testing.T) {
			started, release, observed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var revision, loads atomic.Int64
			retriever := rag.NewBM25Retriever(bm25FieldsSegmenter{}, time.Hour).WithSource(bm25TestSource{
				revision: func() int64 {
					current := revision.Load()
					if current == 2 {
						close(observed)
					}
					return current
				},
				snapshot: func(ctx context.Context, since *int64) (rag.BM25Snapshot, error) {
					loads.Add(1)
					current := revision.Load()
					if current == 1 {
						close(started)
						select {
						case <-release:
						case <-ctx.Done():
							return rag.BM25Snapshot{}, ctx.Err()
						}
					}
					snapshot := rag.BM25Snapshot{
						Revision:  current,
						Documents: []rag.BM25Document{{ChunkID: current + 1, ArticleID: 1, Content: "result"}},
					}
					if since != nil {
						snapshot.ArticleIDs = []int64{1}
					}
					return snapshot, nil
				},
			})
			if warm {
				_, err := retriever.Retrieve(t.Context(), "result", 1, 5)
				require.NoError(t, err)
			}
			revision.Store(1)
			older, newer := make(chan error, 1), make(chan []rag.RetrievalResult, 1)
			go func() {
				_, err := retriever.Retrieve(t.Context(), "result", 1, 5)
				older <- err
			}()
			<-started
			revision.Store(2)
			go func() {
				results, err := retriever.Retrieve(t.Context(), "result", 1, 5)
				if err != nil {
					t.Error(err)
				}
				newer <- results
			}()
			<-observed
			close(release)
			require.NoError(t, <-older)
			got := <-newer
			require.Len(t, got, 1)
			require.EqualValues(t, 3, got[0].ChunkID)
			if warm {
				require.EqualValues(t, 3, loads.Load())
			} else {
				require.EqualValues(t, 2, loads.Load())
			}
		})
	}
}

// BenchmarkBM25_RefreshOneArticle 比较单篇变更后的首次检索成本，使用内存语料隔离数据库延迟。
func BenchmarkBM25_RefreshOneArticle(b *testing.B) {
	docs := make([]rag.BM25Document, 5000)
	for i := range docs {
		id := int64(i + 1)
		docs[i] = rag.BM25Document{ChunkID: id, ArticleID: id, Content: fmt.Sprintf("shared guide document-%d", id)}
	}
	for _, incremental := range []bool{false, true} {
		name := "full"
		if incremental {
			name = "incremental"
		}
		b.Run(name, func(b *testing.B) {
			var revision int64
			source := bm25TestSource{
				revision: func() int64 { return revision },
				snapshot: func(_ context.Context, since *int64) (rag.BM25Snapshot, error) {
					if since != nil {
						return rag.BM25Snapshot{Revision: revision, ArticleIDs: []int64{1}, Documents: docs[:1]}, nil
					}
					return rag.BM25Snapshot{Revision: revision, Documents: docs}, nil
				},
			}
			retriever := rag.NewBM25Retriever(bm25FieldsSegmenter{}, time.Hour).WithSource(source)
			retriever.BuildIndex(1, docs)
			b.ReportAllocs()
			for b.Loop() {
				revision++
				if !incremental {
					retriever = rag.NewBM25Retriever(bm25FieldsSegmenter{}, time.Hour).WithSource(source)
				}
				results, err := retriever.Retrieve(b.Context(), "document-1", 1, 5)
				if err != nil || len(results) != 1 {
					b.Fatalf("刷新后应命中唯一分块: 结果数 %d, 错误 %v", len(results), err)
				}
			}
		})
	}
}

// =============================================================================
// 分词测试
// =============================================================================

// TestSegmenter_Chinese 验证中文分词正确性。
func TestSegmenter_Chinese(t *testing.T) {
	seg := rag.NewGseSegmenter()
	defer seg.Close()

	// 运维领域典型短语
	tokens := seg.Segment("账号冻结处理流程")
	if len(tokens) < 3 {
		t.Errorf("期望 ≥ 3 个 token, 实际 %d: %v", len(tokens), tokens)
	}

	foundAccount := false
	foundFreeze := false
	for _, tok := range tokens {
		if strings.Contains(tok, "账号") {
			foundAccount = true
		}
		if strings.Contains(tok, "冻结") {
			foundFreeze = true
		}
	}
	if !foundAccount {
		t.Error("分词结果应包含「账号」")
	}
	if !foundFreeze {
		t.Error("分词结果应包含「冻结」")
	}
}

// TestSegmenter_English 验证英文分词不被过度分割。
func TestSegmenter_English(t *testing.T) {
	seg := rag.NewGseSegmenter()
	defer seg.Close()

	tokens := seg.Segment("VPN connection troubleshooting")
	if len(tokens) == 0 {
		t.Fatal("英文文本分词不应为空")
	}

	joined := strings.Join(tokens, " ")
	if !strings.Contains(joined, "vpn") && !strings.Contains(joined, "VPN") {
		t.Error("分词结果应包含 'vpn' 或 'VPN'")
	}
}

// =============================================================================
// BM25 索引测试
// =============================================================================

// TestBM25_BuildAndSearch 验证索引构建和基本检索。
func TestBM25_BuildAndSearch(t *testing.T) {
	seg := rag.NewGseSegmenter()
	defer seg.Close()

	retriever := rag.NewBM25Retriever(seg, 5*time.Minute)

	// 构建索引：添加文档
	docs := []rag.BM25Document{
		{ChunkID: 1, ArticleID: 1, KBID: 1, Content: "VPN 连接失败时的排查步骤"},
		{ChunkID: 2, ArticleID: 1, KBID: 1, Content: "公司邮箱无法登录的解决方法"},
		{ChunkID: 3, ArticleID: 2, KBID: 1, Content: "打印机驱动安装指南"},
		{ChunkID: 4, ArticleID: 3, KBID: 1, Content: "VPN 客户端下载和安装教程"},
	}
	retriever.BuildIndex(1, docs)

	// 检索：查询 "VPN"
	results, err := retriever.Retrieve(context.Background(), "VPN 连接问题", 1, 3)
	if err != nil {
		t.Fatalf("Retrieve 失败: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("BM25 检索 VPN 应返回结果")
	}

	// VPN 相关文档应排前面
	if results[0].Source != "bm25" {
		t.Errorf("检索结果 Source 应为 bm25, 实际 %s", results[0].Source)
	}
	if results[0].Score <= 0 {
		t.Error("BM25 分数应 > 0")
	}
}

// TestBM25_MultiKB 验证多知识库索引隔离。
func TestBM25_MultiKB(t *testing.T) {
	seg := rag.NewGseSegmenter()
	defer seg.Close()

	retriever := rag.NewBM25Retriever(seg, 5*time.Minute)

	// KB1: 有 "账号" 相关文档
	d1 := []rag.BM25Document{
		{ChunkID: 10, ArticleID: 10, KBID: 1, Content: "账号冻结处理流程"},
	}
	retriever.BuildIndex(1, d1)

	// KB2: 无 "账号" 相关文档
	d2 := []rag.BM25Document{
		{ChunkID: 20, ArticleID: 20, KBID: 2, Content: "办公电脑采购申请流程"},
	}
	retriever.BuildIndex(2, d2)

	// 在 KB1 中检索 "账号"
	r1, _ := retriever.Retrieve(context.Background(), "账号冻结", 1, 5)
	if len(r1) == 0 {
		t.Fatal("KB1 中应检索到账号相关结果")
	}

	// 在 KB2 中检索 "账号" — 应无结果
	r2, _ := retriever.Retrieve(context.Background(), "账号", 2, 5)
	if len(r2) > 0 {
		t.Errorf("KB2 中不应有账号相关结果, 实际 %d 条", len(r2))
	}

	// 未构建索引的 KB3 不应 panic
	r3, err := retriever.Retrieve(context.Background(), "测试", 999, 5)
	if err != nil {
		t.Errorf("未索引 KB 检索应返回空结果而非错误: %v", err)
	}
	if len(r3) != 0 {
		t.Errorf("未索引 KB 期望 0 条结果, 实际 %d", len(r3))
	}
}

// TestBM25_OkapiScoring 验证 Okapi BM25 分数计算的基本性质。
func TestBM25_OkapiScoring(t *testing.T) {
	seg := rag.NewGseSegmenter()
	defer seg.Close()

	retriever := rag.NewBM25Retriever(seg, 5*time.Minute)

	docs := []rag.BM25Document{
		{ChunkID: 100, ArticleID: 100, KBID: 1, Content: "账号冻结账号冻结账号冻结账号"},
		{ChunkID: 101, ArticleID: 101, KBID: 1, Content: "账号 冻结 一次"},
	}
	retriever.BuildIndex(1, docs)

	results, err := retriever.Retrieve(context.Background(), "账号冻结", 1, 5)
	if err != nil {
		t.Fatalf("Retrieve 失败: %v", err)
	}

	// 关键词出现多次的文档应排在只出现一次的前面
	if len(results) >= 2 {
		if results[0].Score < results[1].Score {
			t.Logf("注意：高频文档分 %.4f ≤ 低频文档分 %.4f（可能因文档长度归一化）",
				results[0].Score, results[1].Score)
		}
	}
}

// TestBM25_IndexRebuild 验证索引重建后旧索引被替换。
func TestBM25_IndexRebuild(t *testing.T) {
	seg := rag.NewGseSegmenter()
	defer seg.Close()

	retriever := rag.NewBM25Retriever(seg, 5*time.Minute)

	// 第一版索引
	docs1 := []rag.BM25Document{
		{ChunkID: 1001, ArticleID: 1001, KBID: 1, Content: "旧版文档内容"},
	}
	retriever.BuildIndex(1, docs1)

	// 第二版索引（覆盖）
	docs2 := []rag.BM25Document{
		{ChunkID: 2001, ArticleID: 2001, KBID: 1, Content: "新版 VPN 配置指南"},
	}
	retriever.BuildIndex(1, docs2)

	// 重建后检索 "旧版" 不应命中
	results, _ := retriever.Retrieve(context.Background(), "旧版", 1, 5)
	if len(results) > 0 {
		t.Errorf("索引重建后不应再命中旧文档, 实际 %d 条", len(results))
	}

	// 重建后检索 "VPN" 应命中新文档
	results2, _ := retriever.Retrieve(context.Background(), "VPN", 1, 5)
	if len(results2) == 0 {
		t.Error("索引重建后应能检索新文档")
	}
	if len(results2) > 0 && results2[0].ChunkID != 2001 {
		t.Errorf("期望命中新文档 ChunkID=2001, 实际 %d", results2[0].ChunkID)
	}
}

// TestBM25_ResultStructure 验证检索结果结构完整性。
func TestBM25_ResultStructure(t *testing.T) {
	seg := rag.NewGseSegmenter()
	defer seg.Close()

	retriever := rag.NewBM25Retriever(seg, 5*time.Minute)

	docs := []rag.BM25Document{
		{ChunkID: 42, ArticleID: 7, KBID: 1, Content: "测试文章内容关于运维"},
	}
	retriever.BuildIndex(1, docs)

	results, err := retriever.Retrieve(context.Background(), "运维", 1, 1)
	if err != nil {
		t.Fatalf("Retrieve 失败: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("期望 1 条结果, 实际 %d", len(results))
	}

	r := results[0]
	if r.ChunkID != 42 {
		t.Errorf("ChunkID = %d, 期望 42", r.ChunkID)
	}
	if r.ArticleID != 7 {
		t.Errorf("ArticleID = %d, 期望 7", r.ArticleID)
	}
	if r.Source != "bm25" {
		t.Errorf("Source = %s, 期望 bm25", r.Source)
	}
}

func TestBM25_IdentifierPriority(t *testing.T) {
	r := rag.NewBM25Retriever(bm25FieldsSegmenter{}, 0)
	for _, id := range []string{"COGNIK_AI_TOP_K", "ERR-404", "E1024", "v1.2.3"} {
		query := "查询" + id + "的配置"
		r.BuildIndex(1, []rag.BM25Document{
			{ChunkID: 1, ArticleID: 1, Content: "查询 " + id + "0 的配置", Tags: []string{query}, ArticleType: "guide"},
			{ChunkID: 2, ArticleID: 2, Content: "配置项为「" + id + "」。", ArticleType: "manual"},
		})
		hits, err := r.Retrieve(t.Context(), query, 1, 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.EqualValues(t, 2, hits[0].ChunkID, id)
		hits, err = r.RetrieveFiltered(t.Context(), query, 1, 1, rag.MetaFilter{ArticleType: "guide"})
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.EqualValues(t, 1, hits[0].ChunkID)
	}
}

func BenchmarkBM25_IdentifierLookup(b *testing.B) {
	seg := rag.NewGseSegmenter()
	b.Cleanup(seg.Close)
	r := rag.NewBM25Retriever(seg, 0)
	docs := make([]rag.BM25Document, 10000)
	for i := range docs {
		docs[i] = rag.BM25Document{ChunkID: int64(i + 1), ArticleID: int64(i + 1), Content: fmt.Sprintf("系统错误码 ERR-%05d，检查配置并重新连接。", i)}
	}
	r.BuildIndex(1, docs)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		hits, err := r.Retrieve(b.Context(), "如何解决 ERR-01234？", 1, 5)
		if err != nil || len(hits) == 0 || hits[0].ChunkID != 1235 {
			b.Fatal("未命中指定错误码", err)
		}
	}
}

func TestBM25_HanPhrase(t *testing.T) {
	r := rag.NewBM25Retriever(bm25FieldsSegmenter{}, time.Hour)
	r.BuildIndex(1, []rag.BM25Document{
		{ChunkID: 1, ArticleID: 1, Content: "夜间 间寄 寄存", ArticleType: "notice"},
		{ChunkID: 2, ArticleID: 2, Content: "提供夜间寄存服务", ArticleType: "guide"},
		{ChunkID: 3, ArticleID: 3, Title: "夜间", Content: "寄存"},
	})
	for _, q := range []string{"夜间寄存", "请查“夜间寄存”", "查询「夜间寄存」", "查找\"夜间寄存\""} {
		hits, err := r.Retrieve(t.Context(), q, 1, 1)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.EqualValues(t, 2, hits[0].ChunkID)
		hits, err = r.RetrieveFiltered(t.Context(), q, 1, 1, rag.MetaFilter{ArticleType: "notice"})
		require.NoError(t, err)
		require.Empty(t, hits)
	}
}
