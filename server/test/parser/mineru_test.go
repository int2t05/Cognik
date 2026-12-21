// Package parser_test 提供 parser 包及子包的集成测试。
//
// mineru_test.go 测试 MinerU 云端引擎的构造逻辑。
// 真实 API 调用仅在 MINERU_API_KEY 环境变量存在时执行，否则 t.Skip。
package parser_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"cognik/internal/infra/config"
	"cognik/internal/parser"
	"cognik/internal/parser/mineru"

	"github.com/stretchr/testify/require"
)

// 使用回环服务验证上传、轮询、下载和本地降级。
func TestMinerUCloudAndFallback(t *testing.T) {
	original := createMinimalDocx(t)
	archive := zipDocxFixture(t, map[string]string{"result.md": "来自云端的正文"})
	for _, mode := range []string{"成功", "上传入口限频", "轮询请求超时", "下载请求超时"} {
		t.Run(mode, func(t *testing.T) {
			stalled := make(chan struct{}, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				base := "http://" + r.Host
				waitForCancel := func() {
					select {
					case <-r.Context().Done():
						stalled <- struct{}{}
					case <-time.After(3 * time.Second):
					}
				}
				switch r.Method + " " + r.URL.Path {
				case "POST /file-urls/batch":
					if r.Header.Get("Authorization") != "Bearer fixture" {
						http.Error(w, "身份不符", http.StatusUnauthorized)
						return
					}
					if mode == "上传入口限频" {
						http.Error(w, "暂时限频", http.StatusTooManyRequests)
						return
					}
					fmt.Fprintf(w, `{"code":0,"data":{"batch_id":"1","file_urls":["%s/upload"]}}`, base)
				case "PUT /upload":
					body, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(body, original) || r.Header.Get("Authorization") != "" {
						http.Error(w, "上传内容或凭据不符", http.StatusBadRequest)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case "GET /extract-results/batch/1":
					if mode == "轮询请求超时" {
						waitForCancel()
						return
					}
					fmt.Fprintf(w, `{"code":0,"data":{"extract_result":[{"state":"done","full_zip_url":"%s/result.zip"}]}}`, base)
				case "GET /result.zip":
					if mode == "下载请求超时" {
						waitForCancel()
						return
					}
					_, _ = w.Write(archive)
				default:
					http.NotFound(w, r)
				}
			})
			api := httptest.NewServer(handler)
			defer api.Close()
			engine := mineru.NewEngine(config.MinerUConfig{APIKey: "fixture", Endpoint: api.URL, Timeout: 300 * time.Millisecond})
			result, err := parser.NewParser(parser.WithMinerU(engine)).
				ParseSizedContext(t.Context(), bytes.NewReader(original), int64(len(original)), "docx")
			require.NoError(t, err)
			if mode == "成功" {
				require.Equal(t, "来自云端的正文", result.Markdown)
				return
			}
			require.Contains(t, result.Markdown, "DOCX 运维文档测试内容")
			if mode == "轮询请求超时" || mode == "下载请求超时" {
				select {
				case <-stalled:
				case <-time.After(time.Second):
					t.Fatal("截止后应取消云端请求")
				}
			}
		})
	}
}

func TestMinerUCallerCancellationStopsParsing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer api.Close()
	engine := mineru.NewEngine(config.MinerUConfig{APIKey: "fixture", Endpoint: api.URL})
	result, err := parser.NewParser(parser.WithMinerU(engine)).ParseContext(ctx, bytes.NewReader(createMinimalDocx(t)), "docx")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
}

// TestMinerU_NewEngine_NoKey 验证 API Key 为空时返回 nil（触发本地降级）。
func TestMinerU_NewEngine_NoKey(t *testing.T) {
	engine := mineru.NewEngine(config.MinerUConfig{
		APIKey:   "",
		Endpoint: "https://mineru.net/api/v4",
	})
	if engine != nil {
		t.Error("API Key 为空时 NewEngine 应返回 nil")
	}
}

// TestMinerU_NewEngine_WithKey 验证 API Key 非空时返回有效引擎实例。
func TestMinerU_NewEngine_WithKey(t *testing.T) {
	engine := mineru.NewEngine(config.MinerUConfig{
		APIKey:   "test-key",
		Endpoint: "https://mineru.net/api/v4",
	})
	if engine == nil {
		t.Fatal("API Key 非空时 NewEngine 应返回非 nil 引擎")
	}
}

// TestMinerU_NewEngine_DefaultEndpoint 验证 Endpoint 为空时使用默认值。
func TestMinerU_NewEngine_DefaultEndpoint(t *testing.T) {
	engine := mineru.NewEngine(config.MinerUConfig{
		APIKey: "test-key",
	})
	if engine == nil {
		t.Fatal("API Key 非空时 NewEngine 应返回非 nil 引擎")
	}
}

// TestMinerU_Parse_RealAPI 真实 MinerU API 调用测试。
//
// 仅在 MINERU_API_KEY 环境变量存在时执行，否则跳过。
// 测试用合成 PDF 验证 MinerU 解析链路。
func TestMinerU_Parse_RealAPI(t *testing.T) {
	apiKey := os.Getenv("MINERU_API_KEY")
	if apiKey == "" {
		t.Skip("跳过 MinerU API 测试：未设置 MINERU_API_KEY 环境变量")
	}

	engine := mineru.NewEngine(config.MinerUConfig{
		APIKey:   apiKey,
		Endpoint: "https://mineru.net/api/v4",
	})
	if engine == nil {
		t.Fatal("API Key 存在时 NewEngine 应返回非 nil 引擎")
	}

	// 构造小型 PDF 测试文件
	pdfBytes := createMinimalPDF(t)

	result, err := engine.Parse(bytes.NewReader(pdfBytes), "test.pdf")
	if err != nil {
		t.Fatalf("MinerU 解析失败: %v", err)
	}
	if result == nil {
		t.Fatal("MinerU 解析结果不应为 nil")
	}
	require.Contains(t, result.Markdown, "Cognik Document Parser")
}
