// 验证 Tavily 搜索请求包含查询词和结果数量上限。
package adapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTavilySearchSendsQueryAndLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request tavilyRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
			r.Method != http.MethodPost || r.URL.Path != "/search" ||
			r.Header.Get("Authorization") != "Bearer fixture" ||
			request.Query != "PostgreSQL pg_dump" || request.MaxResults != 2 {
			http.Error(w, "搜索请求不符", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"PostgreSQL","url":"https://www.postgresql.org/","content":"locator only"}]}`))
	}))
	defer server.Close()

	client := NewTavilyClient("fixture")
	client.baseURL = server.URL
	results, err := client.Search(t.Context(), "PostgreSQL pg_dump", 2)
	require.NoError(t, err)
	require.Equal(t, []WebSearchResult{{Title: "PostgreSQL", URL: "https://www.postgresql.org/", Engine: "tavily", Locator: "locator only"}}, results)
	data, err := json.Marshal(results)
	require.NoError(t, err)
	require.NotContains(t, string(data), "locator only")
}
