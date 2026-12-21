//go:build integration

package integration_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cognik/internal/shared/model"

	"github.com/stretchr/testify/require"
)

// TestAPI_BrowserJourneys 用已构建的 Next.js 和隔离 API 验证关键浏览器旅程。
func TestAPI_BrowserJourneys(t *testing.T) {
	if os.Getenv("COGNIK_BROWSER_E2E") != "1" {
		t.Skip("设置 COGNIK_BROWSER_E2E=1 运行浏览器验收")
	}
	require.True(t, strings.HasPrefix(os.Getenv("COGNIK_API_TEST_DB"), "cognik_browser_"),
		"请指定独立的 cognik_browser_ 测试数据库")

	// Next.js 构建产物默认将 API 请求代理到 localhost:8080。
	listener, err := net.Listen("tcp", "127.0.0.1:8080")
	require.NoError(t, err)
	defer listener.Close()

	resumed := make(chan struct{})
	var resumeOnce sync.Once
	ts := startAPITestServerWithModels(t, nil, func(w http.ResponseWriter, req *http.Request, role, question string) bool {
		if role != "user" {
			return false
		}
		switch question {
		case "浏览器断线续传验收", "浏览器取消生成验收":
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"这是已收到的前半段，\"}}]}\n\n")
			if err := http.NewResponseController(w).Flush(); err != nil {
				return true
			}
		default:
			return false
		}
		if question == "浏览器取消生成验收" {
			<-req.Context().Done()
			return true
		}
		select {
		case <-resumed:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"后半段已经到达。\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		case <-req.Context().Done():
		}
		return true
	})
	defer ts.close()
	// 同时分配两个菜单，验证前端按权限显示，避免误用菜单关联作为授权。
	require.NoError(t, ts.DB.Create(&[]model.Menu{
		{Name: "工单管理", Path: "/admin/tickets", Icon: "ticket", Type: "menu"},
		{Name: "系统配置", Path: "/admin/config/system", Icon: "config", Type: "menu"},
	}).Error)
	require.NoError(t, ts.DB.Exec("INSERT INTO role_menus (role_id, menu_id) SELECT roles.id, menus.id FROM roles CROSS JOIN menus").Error)
	target, err := url.Parse(ts.BaseURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	// 续传接口发出快照响应头后，才让模型输出剩余文字。
	proxy.ModifyResponse = func(resp *http.Response) error {
		req := resp.Request
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/stream") &&
			req.URL.Query().Has("message_id") && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			resumeOnce.Do(func() { close(resumed) })
		}
		return nil
	}
	api := &http.Server{Handler: proxy, ReadHeaderTimeout: 5 * time.Second}
	defer api.Close()
	go api.Serve(listener)

	web := filepath.Join("..", "..", "..", "web")
	frontend, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	frontendURL := "http://" + frontend.Addr().String()
	port := strconv.Itoa(frontend.Addr().(*net.TCPAddr).Port)
	require.NoError(t, frontend.Close())

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	logFile, err := os.Create(filepath.Join(t.TempDir(), "next.log"))
	require.NoError(t, err)
	defer logFile.Close()
	next := exec.CommandContext(ctx, "node", "node_modules/next/dist/bin/next", "start", "-H", "127.0.0.1", "-p", port)
	next.Dir = web
	next.Env = append(os.Environ(), "NODE_OPTIONS=--dns-result-order=ipv4first")
	next.Stdout, next.Stderr = logFile, logFile
	require.NoError(t, next.Start())
	defer func() {
		cancel()
		_ = next.Wait()
		if t.Failed() {
			log, _ := os.ReadFile(logFile.Name())
			t.Logf("Next.js 启动日志：\n%s", log)
		}
	}()

	client := &http.Client{Timeout: time.Second}
	require.Eventually(t, func() bool {
		resp, err := client.Get(frontendURL + "/login")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode == http.StatusOK
	}, 30*time.Second, 250*time.Millisecond, "前端未就绪，请先在 web 目录执行 npm run build")

	playwright := exec.CommandContext(ctx, "node", "node_modules/@playwright/test/cli.js",
		"test", "--project=e2e", "--workers=1", "--reporter=list",
		"--grep", "直接向 Agent 提问|Turbo 模式切换|可续传对话|后台发布文档|手工工单闭环")
	playwright.Dir = web
	playwright.Env = append(os.Environ(),
		"PLAYWRIGHT_BASE_URL="+frontendURL,
		"PLAYWRIGHT_API_URL="+ts.BaseURL,
		"PLAYWRIGHT_ADMIN_USERNAME=apitest_admin",
		"PLAYWRIGHT_REPORTER_USERNAME=apitest_reporter",
		"PLAYWRIGHT_OPERATOR_USERNAME=apitest_operator",
		"PLAYWRIGHT_EXPECTED_ANSWER=本地测试回复",
		"PLAYWRIGHT_EXPECT_SAME_ORIGIN=1",
		"PLAYWRIGHT_STREAM_FIXTURE=1",
	)
	output, err := playwright.CombinedOutput()
	require.NoError(t, err, "%s", output)
	t.Logf("%s", output)
}
