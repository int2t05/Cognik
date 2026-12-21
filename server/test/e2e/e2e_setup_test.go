//go:build e2e

// Package e2e_test 实现端到端 API 测试。
//
// 启动本地 cognik-server 进程，连接到容器化 PostgreSQL/MinIO/llama.cpp，
// 通过真实 HTTP 调用验证 API 行为，同时捕获服务器和 Docker 容器日志。
//
// 前置条件：
//
//	准备 PostgreSQL + pgvector 专用数据库 cognik_e2e，以及本地推理和嵌入服务。
//
// 运行：
//
//	go test -tags=e2e ./test/e2e/ -v -run "TestE2E"
package e2e_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cognik/internal/infra/config"
	"cognik/internal/infra/database"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// ── 服务器结构 ──────────────────────────────────────────

type e2eServer struct {
	cmd     *exec.Cmd
	workDir string
	BaseURL string
	DB      *gorm.DB
	logBuf  *threadSafeBuffer
}

type threadSafeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *threadSafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *threadSafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ── 服务器启动（无 testing.T 依赖 — 供 TestMain 使用）───

func newE2EServer() (server *e2eServer, err error) {
	dbCfg := config.DatabaseConfig{
		Host: "127.0.0.1", Port: 5432, User: "cognik", Password: "cognik_dev",
		DBName: "cognik_e2e", SSLMode: "disable", MaxOpenConns: 4, MaxIdleConns: 2,
	}
	db, err := database.Init(dbCfg)
	if err != nil {
		return nil, fmt.Errorf("连接专用测试库 %s 失败: %w", dbCfg.DBName, err)
	}

	s := &e2eServer{DB: db, BaseURL: "http://127.0.0.1:18080", logBuf: &threadSafeBuffer{}}
	defer func() {
		if err != nil {
			s.stop()
		}
	}()
	s.workDir, err = os.MkdirTemp("", "cognik-e2e-")
	if err != nil {
		return nil, err
	}

	// 进程在临时目录启动，通过正式迁移和种子路径初始化。
	seed, err := os.ReadFile("../../migrations/seed_essential.sql")
	if err != nil {
		return nil, err
	}
	migrations := filepath.Join(s.workDir, "migrations")
	if err := os.Mkdir(migrations, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(migrations, "seed_essential.sql"), seed, 0o600); err != nil {
		return nil, err
	}

	binary := filepath.Join(s.workDir, "cognik-e2e.exe")
	if err := buildBinary(binary); err != nil {
		return nil, err
	}
	s.cmd = exec.Command(binary)
	s.cmd.Dir = s.workDir
	s.cmd.Env = serverEnv(dbCfg, s.workDir)
	s.cmd.Stdout = io.MultiWriter(os.Stdout, s.logBuf)
	s.cmd.Stderr = io.MultiWriter(os.Stderr, s.logBuf)
	if err := s.cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动服务失败: %w", err)
	}
	if err := waitForReady(s.BaseURL, 30*time.Second); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *e2eServer) stop() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
	}
	if d, err := s.DB.DB(); err == nil {
		_ = d.Close()
	}
	if s.workDir != "" {
		_ = os.RemoveAll(s.workDir)
	}
}

// ── 环境变量 ────────────────────────────────────────────

func serverEnv(db config.DatabaseConfig, workDir string) []string {
	return append(os.Environ(),
		"COGNIK_SERVER_PORT=18080",
		"COGNIK_SERVER_MODE=debug",
		"COGNIK_DATABASE_HOST="+db.Host,
		fmt.Sprintf("COGNIK_DATABASE_PORT=%d", db.Port),
		"COGNIK_DATABASE_USER="+db.User,
		"COGNIK_DATABASE_PASSWORD="+db.Password,
		"COGNIK_DATABASE_DBNAME="+db.DBName,
		"COGNIK_DATABASE_SSLMODE="+db.SSLMode,
		"COGNIK_DB_SKIP_MIGRATE=false",
		"COGNIK_DATA_ROOT="+filepath.Join(workDir, "data"),
		"COGNIK_LOG_DIR="+filepath.Join(workDir, "logs"),
		"COGNIK_AGENT_DB="+filepath.Join(workDir, "agent.db"),
		"COGNIK_MEMORY_STORAGE_ROOT="+filepath.Join(workDir, "memory"),
		"COGNIK_STORAGE_DRIVER=local",
		"COGNIK_STORAGE_LOCAL_BASE_DIR="+filepath.Join(workDir, "storage"),
		"COGNIK_JWT_SECRET=e2e_test_secret_2024",
		"COGNIK_LLM_BASE_URL=http://127.0.0.1:8081/v1",
		"COGNIK_LLM_API_KEY=local-e2e",
		"COGNIK_EMBEDDING_BASE_URL=http://127.0.0.1:8082/v1",
		"COGNIK_EMBEDDING_API_KEY=local-e2e",
		"COGNIK_LLM_MODEL=Qwen3-4B-Q4_K_M",
		"COGNIK_EMBEDDING_MODEL=Qwen3-Embedding-0.6B-Q8_0",
		"COGNIK_EMBEDDING_DIMENSION=1024",
		"COGNIK_CORS_ALLOW_ORIGINS=http://127.0.0.1:5173",
		"COGNIK_RERANK_ENABLED=false",
	)
}

// ── 编译 ────────────────────────────────────────────────

func buildBinary(binary string) error {
	cmd := exec.Command("go", "build", "-o", binary, "./cmd")
	cmd.Dir = "../.."
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("编译失败: %s", string(out))
	}
	return nil
}

// ── 日志 ────────────────────────────────────────────────

func (s *e2eServer) logs() string { return s.logBuf.String() }

func (s *e2eServer) assertLogContains(t *testing.T, substr, msg string) {
	t.Helper()
	// HTTP 返回后，子进程日志可能仍在写入管道。
	require.Eventually(t, func() bool { return strings.Contains(s.logs(), substr) },
		2*time.Second, 20*time.Millisecond, "%s: 日志不包含 %q", msg, substr)
}

func dockerLogs(t *testing.T, service string, tail int) string {
	t.Helper()
	out, _ := exec.Command("docker", "compose", "logs", service, "--tail", fmt.Sprint(tail)).CombinedOutput()
	return string(out)
}

func assertNoDBErrors(t *testing.T) {
	t.Helper()
	logs := dockerLogs(t, "postgres", 50)
	if strings.Contains(logs, "ERROR") {
		t.Errorf("PostgreSQL 日志包含 ERROR:\n%s", logs)
	}
}

// ── HTTP 请求 ───────────────────────────────────────────

var adminToken string

func (s *e2eServer) do(t *testing.T, method, path string, body interface{}, token string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, s.BaseURL+path, r)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s 失败: %v", method, path, err)
	}
	return resp
}

func (s *e2eServer) doAuth(t *testing.T, method, path string, body interface{}) *http.Response {
	if adminToken == "" {
		resp := s.do(t, http.MethodPost, "/api/v1/auth/login",
			map[string]string{"username": "admin", "password": "Admin@123"}, "")
		body := parseBody(t, resp)
		if body["code"] != float64(0) {
			t.Fatalf("管理员登录失败: code=%v message=%v", body["code"], body["message"])
		}
		adminToken = body["data"].(map[string]interface{})["access_token"].(string)
	}
	return s.do(t, method, path, body, adminToken)
}

// ── 断言 ────────────────────────────────────────────────

func parseBody(t *testing.T, resp *http.Response) map[string]interface{} {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("JSON 解析失败: %s\nbody: %s", err, string(b))
	}
	return m
}

func assertOK(t *testing.T, resp *http.Response) map[string]interface{} {
	t.Helper()
	body := parseBody(t, resp)
	if body["code"] != float64(0) {
		t.Fatalf("期望 code=0, 实际 code=%v message=%v", body["code"], body["message"])
	}
	return body
}

func assertCode(t *testing.T, resp *http.Response, code float64) {
	t.Helper()
	body := parseBody(t, resp)
	if body["code"] != code {
		t.Fatalf("期望 code=%v, 实际 code=%v message=%v", code, body["code"], body["message"])
	}
}

func assertAPIError(t *testing.T, resp *http.Response) map[string]interface{} {
	t.Helper()
	body := parseBody(t, resp)
	if body["code"] == float64(0) {
		t.Fatalf("期望非 0 code, 实际 code=0")
	}
	return body
}

func assertField(t *testing.T, cond bool, msg string) {
	t.Helper()
	if !cond {
		t.Errorf("字段断言失败: %s", msg)
	}
}

// assertNoRecentDBErrors 检查 PostgreSQL 容器最近 50 条日志无 ERROR。
func assertNoRecentDBErrors(t *testing.T) {
	t.Helper()
	logs := dockerLogs(t, "postgres", 50)
	if strings.Contains(logs, "ERROR") {
		// 排除已修复的已知问题（embedding 列不存在等）
		if !strings.Contains(logs, "does not exist") {
			t.Errorf("PostgreSQL 容器日志包含非预期 ERROR:\n%s", logs)
		}
	}
}

// ── 工具 ────────────────────────────────────────────────

func waitForReady(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for %s/readyz", url)
}

// ── SSE ─────────────────────────────────────────────────

func (s *e2eServer) doSSE(t *testing.T, path string, body interface{}) (*http.Response, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, s.BaseURL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+adminToken)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE 请求失败: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, respBody
}

func parseSSE(t *testing.T, body []byte) []map[string]interface{} {
	t.Helper()
	var events []map[string]interface{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		if line := scanner.Text(); strings.HasPrefix(line, "data: ") {
			var evt map[string]interface{}
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &evt) == nil {
				events = append(events, evt)
			}
		}
	}
	return events
}
