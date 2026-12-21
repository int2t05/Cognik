// Package metrics 提供进程内的 Prometheus 运行指标，不记录用户标识或业务正文。
package metrics

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Operation 是固定业务操作列表，避免指标标签随用户或会话数量增长。
type Operation int

const (
	AgentRun Operation = iota
	Embedding
	Retrieval
	IndexingJob
	RetrievalVector
	RetrievalKeyword
	RetrievalRerank
	RetrievalReview
	operationCount
)

var names = [operationCount]string{
	"agent_run", "embedding", "retrieval", "indexing_job",
	"retrieval_vector", "retrieval_keyword", "retrieval_rerank", "retrieval_review",
}

// durationBuckets 兼顾毫秒级本地查询与秒级外部调用，单位转换仅在抓取时执行。
var durationBuckets = [...]time.Duration{
	5 * time.Millisecond, 10 * time.Millisecond, 25 * time.Millisecond, 50 * time.Millisecond,
	100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second,
	2 * time.Second, 3 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second,
	60 * time.Second, 120 * time.Second, 600 * time.Second,
}

type observation struct {
	total    uint64
	errors   uint64
	timeouts uint64
	elapsed  float64
	buckets  [len(durationBuckets)]uint64
}

type samples struct {
	mu sync.Mutex
	observation
}

var operations [operationCount]samples

// Observe 记录一次操作的结果和耗时。
func Observe(operation Operation, start time.Time, err error) {
	observeElapsed(operation, time.Since(start), err)
}

func observeElapsed(operation Operation, elapsed time.Duration, err error) {
	s := &operations[operation]
	var networkErr net.Error
	timeout := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkErr) && networkErr.Timeout())

	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.errors++
		if timeout {
			s.timeouts++
		}
	}
	for i, bound := range durationBuckets {
		if elapsed <= bound {
			s.buckets[i]++
			break
		}
	}
	s.elapsed += elapsed.Seconds()
	s.total++
}

// RetrievalRoute 表示一次检索实际使用的候选来源。
type RetrievalRoute int

const (
	RetrievalHybrid RetrievalRoute = iota
	RetrievalVectorOnly
	RetrievalKeywordOnly
	RetrievalEmpty
	RetrievalFailed
	retrievalRouteCount
)

var routeNames = [retrievalRouteCount]string{"hybrid", "vector_only", "keyword_only", "empty", "failed"}
var routes [retrievalRouteCount]atomic.Uint64

// ObserveRetrievalRoute 记录候选来源、空结果或检索失败。
func ObserveRetrievalRoute(route RetrievalRoute) {
	routes[route].Add(1)
}

// Handler 仅接受预先配置的抓取令牌。
func Handler(token string) http.HandlerFunc {
	expected := []byte("Bearer " + token)
	return func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), expected) != 1 {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		writeSamples(w)
	}
}

func writeSamples(w io.Writer) {
	var snapshot [operationCount]observation
	for i := range operations {
		s := &operations[i]
		s.mu.Lock()
		snapshot[i] = s.observation
		s.mu.Unlock()
	}
	for _, counter := range []struct {
		name  string
		count func(*observation) uint64
	}{
		{"cognik_operations_total", func(s *observation) uint64 { return s.total }},
		{"cognik_operation_errors_total", func(s *observation) uint64 { return s.errors }},
		{"cognik_operation_timeouts_total", func(s *observation) uint64 { return s.timeouts }},
	} {
		fmt.Fprintf(w, "# TYPE %s counter\n", counter.name)
		for i, name := range names {
			fmt.Fprintf(w, "%s{operation=%q} %d\n", counter.name, name, counter.count(&snapshot[i]))
		}
	}
	fmt.Fprintln(w, "# TYPE cognik_operation_duration_seconds_total counter")
	for i, name := range names {
		fmt.Fprintf(w, "cognik_operation_duration_seconds_total{operation=%q} %.9f\n", name, snapshot[i].elapsed)
	}
	fmt.Fprintln(w, "# TYPE cognik_operation_duration_seconds histogram")
	for i, name := range names {
		s := &snapshot[i]
		var cumulative uint64
		for bucket, bound := range durationBuckets {
			cumulative += s.buckets[bucket]
			fmt.Fprintf(w, "cognik_operation_duration_seconds_bucket{operation=%q,le=\"%g\"} %d\n", name, bound.Seconds(), cumulative)
		}
		fmt.Fprintf(w, "cognik_operation_duration_seconds_bucket{operation=%q,le=\"+Inf\"} %d\n", name, s.total)
		fmt.Fprintf(w, "cognik_operation_duration_seconds_sum{operation=%q} %.9f\n", name, s.elapsed)
		fmt.Fprintf(w, "cognik_operation_duration_seconds_count{operation=%q} %d\n", name, s.total)
	}
	fmt.Fprintln(w, "# TYPE cognik_retrieval_routes_total counter")
	for i, name := range routeNames {
		fmt.Fprintf(w, "cognik_retrieval_routes_total{route=%q} %d\n", name, routes[i].Load())
	}
}
