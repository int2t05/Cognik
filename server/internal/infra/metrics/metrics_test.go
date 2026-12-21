// Package metrics 验证抓取认证与耗时桶边界。
package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHandlerExposesRetrievalLatencyHistogram(t *testing.T) {
	samples := &operations[RetrievalVector]
	samples.mu.Lock()
	previous := samples.observation
	samples.observation = observation{}
	samples.mu.Unlock()
	previousRoute := routes[RetrievalKeywordOnly].Swap(0)
	t.Cleanup(func() {
		samples.mu.Lock()
		samples.observation = previous
		samples.mu.Unlock()
		routes[RetrievalKeywordOnly].Store(previousRoute)
	})
	observeElapsed(RetrievalVector, 20*time.Millisecond, nil)
	observeElapsed(RetrievalVector, 3*time.Second, context.DeadlineExceeded)
	observeElapsed(RetrievalVector, 700*time.Second, nil)
	ObserveRetrievalRoute(RetrievalKeywordOnly)
	handler := Handler("fixture")
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	recorder := httptest.NewRecorder()
	handler(recorder, req)
	require.Equal(t, http.StatusUnauthorized, recorder.Code)
	req.Header.Set("Authorization", "Bearer fixture")
	recorder = httptest.NewRecorder()
	handler(recorder, req)
	require.Equal(t, http.StatusOK, recorder.Code)
	for _, line := range []string{
		`cognik_operation_timeouts_total{operation="retrieval_vector"} 1`,
		`cognik_operation_duration_seconds_bucket{operation="retrieval_vector",le="0.01"} 0`,
		`cognik_operation_duration_seconds_bucket{operation="retrieval_vector",le="0.025"} 1`,
		`cognik_operation_duration_seconds_bucket{operation="retrieval_vector",le="3"} 2`,
		`cognik_operation_duration_seconds_bucket{operation="retrieval_vector",le="+Inf"} 3`,
		`cognik_operation_duration_seconds_count{operation="retrieval_vector"} 3`,
		`cognik_operation_duration_seconds_sum{operation="retrieval_vector"} 703.020000000`,
		`cognik_retrieval_routes_total{route="keyword_only"} 1`,
	} {
		require.Contains(t, recorder.Body.String(), line+"\n")
	}
}
