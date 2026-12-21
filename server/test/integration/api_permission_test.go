//go:build integration

// api_permission_test.go — 跨模块 RBAC 权限矩阵集成测试。
//
// 验证：
//   - 报障人 (Reporter) 无法访问任何后台管理端点
//   - 运维人员 (Operator) 有 ticket/knowledge 权限但无 user:manage/system:config
//   - 无 Token 的请求被拒绝
package integration_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// 令牌仍然有效时，后台使用变更后的授权和账户状态。
func TestAPI_Perm_AccessChangesApplyToIssuedToken(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertOK(t, ts.doOperator(t, http.MethodGet, "/api/v1/admin/tickets", nil))
	assertOK(t, ts.doAuth(t, http.MethodPut, fmt.Sprintf("/api/v1/admin/users/%d", ts.OperatorID),
		map[string]any{"real_name": "测试成员", "phone": "13900005789", "role_ids": []int64{}}))
	assertForbidden(t, ts.doOperator(t, http.MethodGet, "/api/v1/admin/tickets", nil))
	assertOK(t, ts.doOperator(t, http.MethodGet, "/api/v1/portal/threads", nil))
	assertOK(t, ts.doAuth(t, http.MethodPost, "/api/v1/admin/users/batch-delete", map[string]any{"ids": []int64{ts.OperatorID}}))
	var count int64
	require.NoError(t, ts.DB.Table("audit_logs").Where("action = ? AND target_id = ? AND operator_id = ?", "user.delete", ts.OperatorID, ts.AdminID).Count(&count).Error)
	require.Equal(t, int64(1), count)
	assertUnauthorized(t, ts.doOperator(t, http.MethodGet, "/api/v1/portal/threads", nil))
}

func TestAPI_Perm_LastAdminCannotLoseAccess(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertBadRequest(t, ts.doAuth(t, http.MethodPut, fmt.Sprintf("/api/v1/admin/users/%d", ts.AdminID),
		map[string]any{"real_name": "测试管理员", "phone": "13900005788", "role_ids": []int64{}}))
	require.NoError(t, ts.DB.Exec(`UPDATE roles SET permissions = permissions || '["user:manage"]'::jsonb
		WHERE id IN (SELECT role_id FROM user_roles WHERE user_id = ?)`, ts.OperatorID).Error)
	assertOK(t, ts.doOperator(t, http.MethodGet, "/api/v1/admin/users", nil))
	assertBadRequest(t, ts.doOperator(t, http.MethodPost, "/api/v1/admin/users/batch-delete", map[string]any{"ids": []int64{ts.AdminID, ts.ReporterID}}))
	assertOK(t, ts.doAuth(t, http.MethodGet, "/api/v1/admin/users", nil))
	assertOK(t, ts.doReporter(t, http.MethodGet, "/api/v1/portal/threads", nil))
	assertOK(t, ts.doOperator(t, http.MethodGet, "/api/v1/admin/tickets", nil))
}

// ── Reporter (报障人 — 仅门户端) ────────────────────────

func TestAPI_Perm_Reporter_AdminUsers(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertForbidden(t, ts.doReporter(t, http.MethodGet, "/api/v1/admin/users", nil))
}

func TestAPI_Perm_Reporter_AdminRoles(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertForbidden(t, ts.doReporter(t, http.MethodGet, "/api/v1/admin/roles", nil))
}

func TestAPI_Perm_Reporter_AdminTickets(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertForbidden(t, ts.doReporter(t, http.MethodGet, "/api/v1/admin/tickets", nil))
}

func TestAPI_Perm_Reporter_AdminKB(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertForbidden(t, ts.doReporter(t, http.MethodGet, "/api/v1/admin/knowledge-bases", nil))
}

func TestAPI_Perm_Reporter_AdminLLM(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertForbidden(t, ts.doReporter(t, http.MethodGet, "/api/v1/admin/configs/llm-info", nil))
}

func TestAPI_Perm_Reporter_AdminDashboard(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertForbidden(t, ts.doReporter(t, http.MethodGet, "/api/v1/admin/dashboard/stats", nil))
}

func TestAPI_Perm_Reporter_AdminAudit(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertForbidden(t, ts.doReporter(t, http.MethodGet, "/api/v1/admin/audit-logs", nil))
}

func TestAPI_Perm_Reporter_AdminConfig(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertForbidden(t, ts.doReporter(t, http.MethodGet, "/api/v1/admin/configs/env", nil))
}

// ── Operator (运维人员 — ticket+knowledge 权限) ────────

func TestAPI_Perm_Operator_TicketRead(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	// 运维人员应有 ticket:read 权限
	assertCode(t, ts.doOperator(t, http.MethodGet, "/api/v1/admin/tickets?page=1&page_size=10", nil), 0)
}

func TestAPI_Perm_Operator_UserManage(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	// 运维人员无 user:manage 权限
	assertForbidden(t, ts.doOperator(t, http.MethodGet, "/api/v1/admin/users", nil))
}

func TestAPI_Perm_Operator_SystemConfig(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	// 运维人员无 system:config 权限
	assertForbidden(t, ts.doOperator(t, http.MethodGet, "/api/v1/admin/configs/llm-info", nil))
}

// ── No Auth ──────────────────────────────────────────────

func TestAPI_Perm_NoAuth(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	// 无 Token 访问任何受保护端点
	assertUnauthorized(t, ts.do(t, http.MethodGet, "/api/v1/admin/users", nil, ""))
	assertUnauthorized(t, ts.do(t, http.MethodGet, "/api/v1/admin/configs/llm-info", nil, ""))
	assertUnauthorized(t, ts.do(t, http.MethodGet, "/api/v1/portal/tickets", nil, ""))
	assertUnauthorized(t, ts.do(t, http.MethodGet, "/api/v1/portal/threads", nil, ""))
}
