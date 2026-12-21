//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/domain/system/audit"
	systemconfig "cognik/internal/domain/system/config"
	"cognik/internal/infra/config"
	"cognik/internal/infra/database"
	"cognik/internal/shared/model"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

func TestAPI_TurboModeSharedAndAudited(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	const path = "/api/v1/admin/configs/turbo"
	assertForbidden(t, ts.doReporter(t, http.MethodPut, path, map[string]bool{"enabled": true}))
	assertBadRequest(t, ts.doAuth(t, http.MethodPut, path, map[string]any{}))
	initial := assertOK(t, ts.doAuth(t, http.MethodGet, path, nil))
	require.Equal(t, false, initial["data"].(map[string]any)["enabled"])

	require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs ADD CONSTRAINT fixture_no_turbo_audit CHECK (action <> 'config.turbo.update') NOT VALID").Error)
	defer func() {
		require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT IF EXISTS fixture_no_turbo_audit").Error)
	}()
	assertServerError(t, ts.doAuth(t, http.MethodPut, path, map[string]bool{"enabled": true}))
	unchanged := assertOK(t, ts.doAuth(t, http.MethodGet, path, nil))
	require.Equal(t, false, unchanged["data"].(map[string]any)["enabled"])
	require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT fixture_no_turbo_audit").Error)

	db, err := database.Init(apiDatabaseConfig())
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	peer := systemconfig.NewTurboMode(db, nil)
	for _, requested := range []bool{true, true, false} {
		got := assertOK(t, ts.doAuth(t, http.MethodPut, path, map[string]bool{"enabled": requested}))
		require.Equal(t, requested, got["data"].(map[string]any)["enabled"])
		shared, err := peer.Enabled(t.Context())
		require.NoError(t, err)
		require.Equal(t, requested, shared)
	}
	var logCount int64
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action = ?", "config.turbo.update").Count(&logCount).Error)
	require.EqualValues(t, 2, logCount)
}

const (
	envConfigPath = "/api/v1/admin/configs/env"
	publicAppName = "/api/v1/public/configs/app_name"
)

// 两个 HTTP 实例共享文件和数据库，并行修改不能丢失字段，接收方实际调用更新后的模型。
func TestAPI_EnvConfigSharedBetweenInstances(t *testing.T) {
	envPath := useTestEnvFile(t)
	ts := startAPITestServer(t)
	defer ts.close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var input struct{ Model string }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Model != "propagated-model" {
			http.Error(w, "模型配置未生效", http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"配置已生效"}}]}`)
	}))
	defer provider.Close()
	peerDB, err := database.Init(apiDatabaseConfig())
	require.NoError(t, err)
	pool, err := peerDB.DB()
	require.NoError(t, err)
	defer pool.Close()
	factory := agent.NewChatModelFactory()
	peer := systemconfig.NewConfigHandler(
		&config.AppConfig{AppName: "Cognik", LLM: config.LLMConfig{Model: "initial-model"}},
		peerDB, audit.NewAuditService(audit.NewAuditRepo(peerDB)), func(next *config.AppConfig) {
			factory.BuildFromEnv(next.LLM.BaseURL, next.LLM.APIKey, next.LLM.Model)
		}, nil)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("userID", ts.AdminID) })
	router.GET("/api/v1/public/configs/:key", peer.GetPublic)
	router.PUT(envConfigPath, peer.UpdateEnvConfig)
	peerHTTP := httptest.NewServer(router)
	defer peerHTTP.Close()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		peer.WatchRuntimeEnv(ctx, 20*time.Millisecond)
	}()
	defer func() { cancel(); <-stopped }()

	assertOK(t, ts.doAuth(t, http.MethodPut, envConfigPath, map[string]string{
		"key": "COGNIK_LLM_BASE_URL", "value": provider.URL,
	}))
	group, groupCtx := errgroup.WithContext(ctx)
	for _, change := range []struct {
		url, token, key, value string
	}{
		{ts.BaseURL, ts.AdminToken, "COGNIK_APP_NAME", "共享配置"},
		{peerHTTP.URL, "", "COGNIK_LLM_MODEL", "peer-model"},
	} {
		group.Go(func() error {
			body, err := json.Marshal(map[string]string{"key": change.key, "value": change.value})
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(groupCtx, http.MethodPut, change.url+envConfigPath, bytes.NewReader(body))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			if change.token != "" {
				req.Header.Set("Authorization", "Bearer "+change.token)
			}
			reply, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			defer reply.Body.Close()
			if reply.StatusCode != http.StatusOK {
				return fmt.Errorf("更新 %s 返回 HTTP %d", change.key, reply.StatusCode)
			}
			return nil
		})
	}
	require.NoError(t, group.Wait())
	saved, err := os.ReadFile(envPath)
	require.NoError(t, err)
	require.Contains(t, string(saved), "共享配置")
	require.Contains(t, string(saved), "peer-model")

	assertOK(t, ts.doAuth(t, http.MethodPut, envConfigPath, map[string]string{
		"key": "COGNIK_LLM_MODEL", "value": "propagated-model",
	}))
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerHTTP.URL+publicAppName, nil)
		if err != nil {
			return false
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		defer response.Body.Close()
		var out struct{ Data string }
		if err := json.NewDecoder(response.Body).Decode(&out); err != nil || out.Data != "共享配置" {
			return false
		}
		model := factory.GetModel()
		if model == nil {
			return false
		}
		msg, err := model.Generate(ctx, []*llm.Message{llm.UserMessage("验证在线配置")})
		return err == nil && msg.Content == "配置已生效"
	}, 2*time.Second, 35*time.Millisecond)
}

func TestEnvConfigDeploymentOverridesFile(t *testing.T) {
	useTestEnvFile(t)
	t.Setenv("COGNIK_APP_NAME", "部署名称")
	cfg, err := config.Load("")
	require.NoError(t, err)
	observed, err := config.ReadRuntimeEnv(cfg)
	require.NoError(t, err)
	require.Equal(t, "部署名称", observed.AppName)
	_, _, err = config.PrepareEnvChange(observed, "COGNIK_APP_NAME", "在线编辑")
	require.ErrorContains(t, err, "部署环境变量")
	for _, entry := range config.GetEnvConfigs(observed) {
		if entry.Key == "COGNIK_APP_NAME" {
			require.False(t, entry.Editable)
		}
	}
}

// useTestEnvFile 将配置接口定位到独立文件，使用与应用启动相同的目录结构。
func useTestEnvFile(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	serverDir := filepath.Join(root, "server")
	envPath := filepath.Join(root, ".env")
	require.NoError(t, os.Mkdir(serverDir, 0700))
	require.NoError(t, os.WriteFile(envPath, []byte("# 保留注释\nCOGNIK_APP_NAME=Cognik\n"), 0600))
	t.Chdir(serverDir)
	return envPath
}

func TestAPI_EnvConfigUpdate(t *testing.T) {
	envPath := useTestEnvFile(t)

	ts := startAPITestServer(t)
	defer ts.close()

	assertUnauthorized(t, ts.do(t, http.MethodGet, envConfigPath, nil, ""))
	assertForbidden(t, ts.doReporter(t, http.MethodGet, envConfigPath, nil))
	initial := assertOK(t, ts.do(t, http.MethodGet, publicAppName, nil, ""))
	require.Equal(t, "Cognik", initial["data"])

	request := map[string]string{"key": "COGNIK_APP_NAME", "value": "审计环境"}
	assertForbidden(t, ts.doReporter(t, http.MethodPut, envConfigPath, request))
	assertOK(t, ts.doAuth(t, http.MethodPut, envConfigPath, request))
	current := assertOK(t, ts.do(t, http.MethodGet, publicAppName, nil, ""))
	require.Equal(t, "审计环境", current["data"])
	saved, err := os.ReadFile(envPath)
	require.NoError(t, err)
	require.Contains(t, string(saved), "# 保留注释")
	require.Contains(t, string(saved), "审计环境")

	for _, request := range []map[string]string{
		{"key": "COGNIK_EMBEDDING_DIMENSION", "value": "2"},
		{"key": "COGNIK_APP_NAME", "value": "无效\n值"},
		{"key": "COGNIK_APP_NAME"},
	} {
		assertBadRequest(t, ts.doAuth(t, http.MethodPut, envConfigPath, request))
		unchanged, err := os.ReadFile(envPath)
		require.NoError(t, err)
		require.Equal(t, saved, unchanged)
	}
	assertConfigAudit(t, ts, ts.AdminID, "COGNIK_APP_NAME", "config.update.applied", "config.update.requested")

	// 授予独立测试账号配置权限，验证审计归属来自本次请求。
	require.NoError(t, ts.DB.Exec(`UPDATE roles SET permissions = permissions || '["system:config"]'::jsonb
		WHERE id IN (SELECT role_id FROM user_roles WHERE user_id = ?)`, ts.OperatorID).Error)
	const syntheticCredential = "local-test-only-credential"
	assertOK(t, ts.doOperator(t, http.MethodPut, envConfigPath,
		map[string]string{"key": "COGNIK_LLM_API_KEY", "value": syntheticCredential}))
	list := assertOK(t, ts.doAuth(t, http.MethodGet, envConfigPath, nil))["data"].([]any)
	for _, item := range list {
		field := item.(map[string]any)
		require.NotEqual(t, syntheticCredential, field["value"])
		if field["key"] == "COGNIK_LLM_API_KEY" {
			require.Equal(t, "***", field["value"])
		}
	}
	assertConfigAudit(t, ts, ts.OperatorID, "COGNIK_LLM_API_KEY", "config.update.applied", "config.update.requested")
}

func TestAPI_EnvConfigWriteFailure(t *testing.T) {
	envPath := useTestEnvFile(t)
	ts := startAPITestServer(t)
	defer ts.close()

	require.NoError(t, os.Rename(envPath, envPath+".saved"))
	assertServerError(t, ts.doAuth(t, http.MethodPut, envConfigPath,
		map[string]string{"key": "COGNIK_APP_NAME", "value": "不会生效"}))
	current := assertOK(t, ts.do(t, http.MethodGet, publicAppName, nil, ""))
	require.Equal(t, "Cognik", current["data"])
	require.NoFileExists(t, envPath)
	fields := assertOK(t, ts.doAuth(t, http.MethodGet, envConfigPath, nil))["data"].([]any)
	for _, field := range fields {
		require.Equal(t, false, field.(map[string]any)["editable"])
	}
	assertConfigAudit(t, ts, ts.AdminID, "COGNIK_APP_NAME", "config.update.failed", "config.update.requested")
}

func TestAPI_EnvConfigAuditUnavailable(t *testing.T) {
	envPath := useTestEnvFile(t)
	ts := startAPITestServer(t)
	defer ts.close()

	// 仅在当前测试库临时约束一类审计记录，模拟数据库在不同阶段拒绝写入。
	t.Run("变更前审计失败", func(t *testing.T) {
		require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs ADD CONSTRAINT test_config_request CHECK (action <> 'config.update.requested')").Error)
		defer func() {
			require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT test_config_request").Error)
		}()
		before, err := os.ReadFile(envPath)
		require.NoError(t, err)
		assertServerError(t, ts.doAuth(t, http.MethodPut, envConfigPath,
			map[string]string{"key": "COGNIK_APP_NAME", "value": "审计未记录"}))
		after, err := os.ReadFile(envPath)
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.Equal(t, "Cognik", assertOK(t, ts.do(t, http.MethodGet, publicAppName, nil, ""))["data"])
		assertConfigAudit(t, ts, ts.AdminID, "COGNIK_APP_NAME")
	})
	t.Run("变更后审计失败", func(t *testing.T) {
		require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs ADD CONSTRAINT test_config_result CHECK (action <> 'config.update.applied')").Error)
		defer func() {
			require.NoError(t, ts.DB.Exec("ALTER TABLE audit_logs DROP CONSTRAINT test_config_result").Error)
		}()
		assertOK(t, ts.doAuth(t, http.MethodPut, envConfigPath,
			map[string]string{"key": "COGNIK_APP_NAME", "value": "文件已保存"}))
		saved, err := os.ReadFile(envPath)
		require.NoError(t, err)
		require.Contains(t, string(saved), "文件已保存")
		require.Equal(t, "文件已保存", assertOK(t, ts.do(t, http.MethodGet, publicAppName, nil, ""))["data"])
		assertConfigAudit(t, ts, ts.AdminID, "COGNIK_APP_NAME", "config.update.requested")
	})
}

// assertConfigAudit 验证审计查询真正返回操作者、同一变更的关联标识和脱敏详情。
func assertConfigAudit(t *testing.T, ts *apiTestServer, operatorID int64, key string, actions ...string) {
	t.Helper()
	url := "/api/v1/admin/audit-logs?target_type=config&keyword=" + key
	result := assertOK(t, ts.doAuth(t, http.MethodGet, url, nil))
	items := result["data"].([]any)
	require.Len(t, items, len(actions))
	var operationID string
	for i, item := range items {
		row := item.(map[string]any)
		require.Equal(t, actions[i], row["action"])
		require.EqualValues(t, operatorID, row["operator_id"])
		require.NotEmpty(t, row["operator_name"])
		var detail map[string]string
		require.NoError(t, json.Unmarshal([]byte(row["detail"].(string)), &detail))
		require.Len(t, detail, 2)
		require.Equal(t, key, detail["key"])
		require.NotEmpty(t, detail["operation_id"])
		if i == 0 {
			operationID = detail["operation_id"]
		}
		require.Equal(t, operationID, detail["operation_id"])
	}
}
