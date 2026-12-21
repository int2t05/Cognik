//go:build integration

// Package rag_test 测量真实 PostgreSQL 快照和中文分词的本地 BM25 路径。
package rag_test

import (
	"context"
	"fmt"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cognik/internal/domain/knowledge"
	"cognik/internal/rag"
	"cognik/internal/shared/model"
	"cognik/test/shared/dbutil"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func BenchmarkBM25Postgres(b *testing.B) {
	db := dbutil.Open(b).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	segmenter := rag.NewGseSegmenter()
	require.True(b, segmenter.Loaded(), "需要加载中文分词词典")
	b.Cleanup(segmenter.Close)
	repo := knowledge.NewKnowledgeRepo(db)
	for _, articleCount := range []int{100, 1000} {
		b.Run(fmt.Sprintf("%d分块", articleCount*10), func(b *testing.B) {
			kbID, targetID := seedBM25Corpus(b, db, articleCount)
			newIndex := func() *rag.BM25Retriever {
				return rag.NewBM25Retriever(segmenter, 0).WithSource(repo)
			}
			for _, mode := range []string{"Cold", "WarmRare", "WarmCommon", "Incremental"} {
				b.Run(mode, func(b *testing.B) {
					idx := newIndex()
					query := "罕见串"
					if mode == "WarmCommon" {
						query = "服务部署"
					}
					if mode != "Cold" {
						checkBM25Query(b, idx, kbID, targetID, query, mode != "WarmCommon")
					}
					latencies := make([]time.Duration, b.N)
					var elapsed time.Duration
					b.ReportAllocs()
					var before runtime.MemStats
					if mode == "Cold" {
						runtime.GC()
						runtime.ReadMemStats(&before)
					}
					b.ResetTimer()
					for i := range b.N {
						b.StopTimer()
						switch mode {
						case "Cold":
							idx = newIndex()
						case "Incremental":
							query = []string{"蓝色", "绿色"}[i%2]
							title := "罕见串 " + query
							require.NoError(b, db.Model(&model.KnowledgeArticle{}).Where("id = ?", targetID).Update("title", title).Error)
						}
						b.StartTimer()
						matches, err := idx.Retrieve(b.Context(), query, kbID, 10)
						b.StopTimer()
						now := b.Elapsed()
						latencies[i], elapsed = now-elapsed, now
						checkBM25Matches(b, matches, err, targetID, mode != "WarmCommon")
					}
					slices.Sort(latencies)
					b.ReportMetric(float64(latencies[(len(latencies)*95+99)/100-1].Nanoseconds())/1000, "p95_us")
					if mode == "Cold" {
						runtime.GC()
						var after runtime.MemStats
						runtime.ReadMemStats(&after)
						runtime.KeepAlive(idx)
						b.ReportMetric(float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)), "heap_delta_B")
					}
				})
			}
		})
	}
}

// BenchmarkBM25PostgresConcurrent 测量固定并发度下混合词频的热查询。
func BenchmarkBM25PostgresConcurrent(b *testing.B) {
	db := dbutil.Open(b).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	pool, err := db.DB()
	require.NoError(b, err)
	segmenter := rag.NewGseSegmenter()
	require.True(b, segmenter.Loaded(), "需要加载中文分词词典")
	b.Cleanup(segmenter.Close)
	repo := knowledge.NewKnowledgeRepo(db)
	for _, articleCount := range []int{100, 1000} {
		b.Run(fmt.Sprintf("%d分块", articleCount*10), func(b *testing.B) {
			kbID, targetID := seedBM25Corpus(b, db, articleCount)
			idx := rag.NewBM25Retriever(segmenter, 0).WithSource(repo)
			checkBM25Query(b, idx, kbID, targetID, "罕见串", true)
			for _, workers := range []int{1, 4, 8} {
				b.Run(fmt.Sprintf("%d并发", workers), func(b *testing.B) {
					latencies := make([]time.Duration, b.N)
					start := make(chan struct{})
					var ready, done sync.WaitGroup
					ready.Add(workers)
					done.Add(workers)
					for worker := range workers {
						go func() {
							defer done.Done()
							ready.Done()
							<-start
							for i := worker; i < b.N; i += workers {
								// 均分两类查询，在并发运行中同时校验低频词的首位召回。
								rare := (i/workers+worker)%2 == 0
								query := "服务部署"
								if rare {
									query = "罕见串"
								}
								started := time.Now()
								matches, err := idx.Retrieve(b.Context(), query, kbID, 10)
								latencies[i] = time.Since(started)
								if err != nil || len(matches) != 10 || (rare && matches[0].ArticleID != targetID) {
									b.Errorf("查询 %q 返回 %d 个结果，排序或状态异常：%v", query, len(matches), err)
									return
								}
							}
						}()
					}
					ready.Wait()
					before := pool.Stats()
					b.ReportAllocs()
					b.ResetTimer()
					close(start)
					done.Wait()
					b.StopTimer()
					after := pool.Stats()
					b.ReportMetric(float64(after.WaitCount-before.WaitCount)/float64(b.N), "pool_wait/op")
					b.ReportMetric(float64(after.MaxIdleClosed-before.MaxIdleClosed)/float64(b.N), "pool_idle_closed/op")
					slices.Sort(latencies)
					b.ReportMetric(float64(latencies[(len(latencies)+1)/2-1].Nanoseconds())/1000, "p50_us")
					b.ReportMetric(float64(latencies[(len(latencies)*95+99)/100-1].Nanoseconds())/1000, "p95_us")
				})
			}
		})
	}
}

// BenchmarkBM25PostgresColdHeap 单独采样活跃堆，避免采样开销混入冷加载延迟基线。
func BenchmarkBM25PostgresColdHeap(b *testing.B) {
	db := dbutil.Open(b).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	segmenter := rag.NewGseSegmenter()
	require.True(b, segmenter.Loaded(), "需要加载中文分词词典")
	b.Cleanup(segmenter.Close)
	repo := knowledge.NewKnowledgeRepo(db)
	for _, articleCount := range []int{100, 1000} {
		b.Run(fmt.Sprintf("%d分块", articleCount*10), func(b *testing.B) {
			kbID, targetID := seedBM25Corpus(b, db, articleCount)
			var peak, peakDelta uint64
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				runtime.GC()
				idx := rag.NewBM25Retriever(segmenter, 0).WithSource(repo)
				samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
				metrics.Read(samples)
				baseline := samples[0].Value.Uint64()
				stop := make(chan struct{})
				observed := make(chan uint64, 1)
				go func() {
					ticker := time.NewTicker(time.Millisecond)
					defer ticker.Stop()
					high := baseline
					for {
						select {
						case <-ticker.C:
							metrics.Read(samples)
							high = max(high, samples[0].Value.Uint64())
						case <-stop:
							metrics.Read(samples)
							observed <- max(high, samples[0].Value.Uint64())
							return
						}
					}
				}()
				b.StartTimer()
				matches, err := idx.Retrieve(b.Context(), "罕见串", kbID, 10)
				b.StopTimer()
				close(stop)
				high := <-observed
				peak = max(peak, high)
				peakDelta = max(peakDelta, high-baseline)
				checkBM25Matches(b, matches, err, targetID, true)
			}
			b.ReportMetric(float64(peak), "sampled_peak_heap_B")
			b.ReportMetric(float64(peakDelta), "sampled_peak_heap_delta_B")
		})
	}
}

func seedBM25Corpus(b *testing.B, db *gorm.DB, articleCount int) (int64, int64) {
	b.Helper()
	kb := model.KnowledgeBase{Name: "本地 BM25 基准", RAGWorkspaceSlug: "bm25-bench-" + uuid.NewString()}
	require.NoError(b, db.Create(&kb).Error)
	b.Cleanup(func() { require.NoError(b, knowledge.NewKnowledgeRepo(db).DeleteKB(context.Background(), kb.ID)) })
	topics := []string{"网络连接检查", "工单通知投递", "对象存储备份", "数据库故障恢复", "用户登录验证",
		"文档审计和归档", "关键词查询与重排", "容器入口配置", "监控告警与采样", "文档发布及索引"}
	articles := make([]model.KnowledgeArticle, articleCount)
	for i := range articles {
		articles[i] = model.KnowledgeArticle{
			KBID: kb.ID, Title: fmt.Sprintf("%s 第%d篇", topics[i%len(topics)], i+1),
			Status: model.ArticleStatusPublished, ProcessStatus: "completed", ArticleType: "guide",
		}
	}
	articles[0].Title += " 罕见串"
	require.NoError(b, db.CreateInBatches(&articles, 100).Error)
	chunks := make([]model.KnowledgeChunk, 0, articleCount*10)
	for i, article := range articles {
		for j := range 10 {
			text := fmt.Sprintf("服务部署前核对%s。第%d段记录操作前置条件、检查结果以及异常时的恢复流程。", topics[(i+j)%len(topics)], j+1)
			chunks = append(chunks, model.KnowledgeChunk{
				ArticleID: article.ID, KBID: kb.ID, ChunkIndex: j, Content: strings.Repeat(text, 5),
			})
		}
	}
	require.NoError(b, db.CreateInBatches(&chunks, 500).Error)
	return kb.ID, articles[0].ID
}

func checkBM25Query(b *testing.B, idx *rag.BM25Retriever, kbID, targetID int64, query string, rare bool) {
	b.Helper()
	matches, err := idx.Retrieve(b.Context(), query, kbID, 10)
	checkBM25Matches(b, matches, err, targetID, rare)
}

func checkBM25Matches(b *testing.B, matches []rag.RetrievalResult, err error, targetID int64, rare bool) {
	b.Helper()
	require.NoError(b, err)
	require.Len(b, matches, 10)
	if rare {
		require.Equal(b, targetID, matches[0].ArticleID)
	}
}
