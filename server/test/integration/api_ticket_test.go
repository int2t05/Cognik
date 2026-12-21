//go:build integration

// api_ticket_test.go — 申告管理接口集成测试（tickets.md 全覆盖）。
//
// 测试端点：
//
//	门户端: POST /portal/tickets | GET /portal/tickets | GET /portal/tickets/:id | PATCH /portal/tickets/:id/supplement
//	后台:   GET /admin/tickets | GET /admin/tickets/:id | PATCH /admin/tickets/:id/status
//	        POST /admin/tickets/:id/records | POST /admin/tickets/:id/knowledge-candidate
package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"cognik/internal/domain/system/audit"
	"cognik/internal/domain/system/message"
	ticketdomain "cognik/internal/domain/ticket"
	"cognik/internal/infra/runtime"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// ── Portal Create ────────────────────────────────────────

func TestAPI_Ticket_PortalCreateFull(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	resp := ts.doReporter(t, http.MethodPost, "/api/v1/portal/tickets", map[string]interface{}{
		"title": "full test ticket", "description": "with all fields", "urgency": 2, "impact_scope": 2,
		"affected_systems": []string{"Email", "VPN"}, "contact_phone": "13800003001",
		"contact_email": "reporter@cognik.local",
	})
	assertCode(t, resp, 0)

	var id int64
	ts.DB.Raw("SELECT id FROM tickets WHERE title = 'full test ticket'").Scan(&id)
	assert.NotZero(t, id, "申告应被创建")
}

func TestAPI_Ticket_PortalCreateWithChatContext(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	resp := ts.doReporter(t, http.MethodPost, "/api/v1/portal/tickets", map[string]interface{}{
		"title": "from chat", "description": "converted from chat", "urgency": 1, "contact_phone": "13800003002",
		"chat_context": map[string]interface{}{
			"session_id": 42, "question": "test?", "answer": "try steps...", "confidence": 0.45,
		},
	})
	assertCode(t, resp, 0)
}

func TestAPI_Ticket_PortalCreateMissingTitle(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertBadRequest(t, ts.doReporter(t, http.MethodPost, "/api/v1/portal/tickets", map[string]interface{}{
		"description": "no title", "urgency": 1, "contact_phone": "13800003003",
	}))
}

func TestAPI_Ticket_PortalCreateMissingPhone(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertBadRequest(t, ts.doReporter(t, http.MethodPost, "/api/v1/portal/tickets", map[string]interface{}{
		"title": "no phone", "description": "desc", "urgency": 1,
	}))
}

// ── Portal List ──────────────────────────────────────────

func TestAPI_Ticket_PortalList(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	// 用 reporter token 创建申告
	ts.seedTicket(t, "reporter ticket", "test", "13800003004")

	body := assertOK(t, ts.doReporter(t, http.MethodGet, "/api/v1/portal/tickets?page=1&page_size=10", nil))
	tickets := body["data"].([]interface{})
	assert.GreaterOrEqual(t, len(tickets), 1)
	tk := tickets[0].(map[string]interface{})
	assert.NotEmpty(t, tk["ticket_no"], "应含 ticket_no")
	assert.NotEmpty(t, tk["status_text"], "应含 status_text")
	assert.NotNil(t, body["total"], "应含 total")
}

// ── Portal Detail ────────────────────────────────────────

func TestAPI_Ticket_PortalDetail(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "portal detail", "test desc", "13800003005")

	body := assertOK(t, ts.doReporter(t, http.MethodGet, fmt.Sprintf("/api/v1/portal/tickets/%d", id), nil))
	detail := body["data"].(map[string]interface{})
	assert.Equal(t, "portal detail", detail["title"])
	assert.NotEmpty(t, detail["description"])
	assert.NotEmpty(t, detail["status_text"])
}

func TestAPI_Ticket_PortalDetailNotFound(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	assertNotFound(t, ts.doReporter(t, http.MethodGet, "/api/v1/portal/tickets/99999", nil))
}

// ── Portal Supplement ────────────────────────────────────

func TestAPI_Ticket_PortalSupplement(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "supplement test", "desc", "13800003006")
	// 先转为需补充信息状态
	ts.DB.Exec("UPDATE tickets SET status = 3 WHERE id = $1", id)

	assertCode(t, ts.doReporter(t, http.MethodPatch, fmt.Sprintf("/api/v1/portal/tickets/%d/supplement", id),
		map[string]string{"content": "补充信息: screenshot attached"}), 0)
}

func TestAPI_Ticket_PortalSupplementNotNeeded(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "supplement fail", "desc", "13800003007")
	// 状态=1（待处理），非需补充信息状态

	assertBadRequest(t, ts.doReporter(t, http.MethodPatch, fmt.Sprintf("/api/v1/portal/tickets/%d/supplement", id),
		map[string]string{"content": "x"}))
}

func TestAPI_Ticket_PortalSupplementEmptyContent(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "supplement empty", "desc", "13800003008")
	ts.DB.Exec("UPDATE tickets SET status = 3 WHERE id = $1", id)

	assertBadRequest(t, ts.doReporter(t, http.MethodPatch, fmt.Sprintf("/api/v1/portal/tickets/%d/supplement", id),
		map[string]string{"content": ""}))
}

// ── Admin List ───────────────────────────────────────────

func TestAPI_Ticket_AdminList(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	for i := 0; i < 2; i++ {
		ts.seedTicket(t, "admin list ticket", "desc", "13800003009")
	}

	body := assertOK(t, ts.doAuth(t, http.MethodGet, "/api/v1/admin/tickets?page=1&page_size=10", nil))
	assert.GreaterOrEqual(t, len(body["data"].([]interface{})), 2)
}

func TestAPI_Ticket_AdminListStatusFilter(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	ts.seedTicket(t, "status filter", "desc", "13800003010")

	body := assertOK(t, ts.doAuth(t, http.MethodGet, "/api/v1/admin/tickets?status=1", nil))
	assert.GreaterOrEqual(t, len(body["data"].([]interface{})), 1, "status=1 应找到待处理申告")
}

func TestAPI_Ticket_AdminListUrgencyFilter(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	body := assertOK(t, ts.doAuth(t, http.MethodGet, "/api/v1/admin/tickets?urgency=1", nil))
	// 已验证过的种子申告 urgency=1，如果结果为空也不应有 code 错误
	t.Logf("urgency=1 结果数: %d", len(body["data"].([]interface{})))
}

// ── Admin Detail ─────────────────────────────────────────

func TestAPI_Ticket_AdminDetail(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "admin detail test", "test desc", "13800003011")

	body := assertOK(t, ts.doAuth(t, http.MethodGet, fmt.Sprintf("/api/v1/admin/tickets/%d", id), nil))
	detail := body["data"].(map[string]interface{})
	assert.Equal(t, "admin detail test", detail["title"])
	assert.NotEmpty(t, detail["ticket_no"])
}

// ── Admin State Machine ──────────────────────────────────

func TestAPI_Ticket_AdminStart(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "start test", "desc", "13800003012")
	assertCode(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
		map[string]string{"action": "start", "result": "assigned to engineer"}), 0)
}

func TestAPI_Ticket_AdminRequestInfo(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "request info test", "desc", "13800003013")
	ts.DB.Exec("UPDATE tickets SET status = 2 WHERE id = $1", id)

	assertCode(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
		map[string]string{"action": "request_info", "result": "need more details"}), 0)
}

func TestAPI_Ticket_AdminResolve(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "resolve test", "desc", "13800003014")
	ts.DB.Exec("UPDATE tickets SET status = 2 WHERE id = $1", id)

	assertCode(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
		map[string]string{"action": "resolve", "result": "fixed"}), 0)
}

// 通知插入失败回滚状态与审计，重试后只写一条消息。
func TestAPI_Ticket_NotificationRollback(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	id := ts.seedTicket(t, "notification rollback", "fixture", "13800003014")
	require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", id).Update("status", model.TicketStatusProcessing).Error)
	require.NoError(t, ts.DB.Exec("ALTER TABLE messages ADD CONSTRAINT fixture_no_resolved CHECK (type <> 'ticket_resolved') NOT VALID").Error)
	defer func() {
		require.NoError(t, ts.DB.Exec("ALTER TABLE messages DROP CONSTRAINT IF EXISTS fixture_no_resolved").Error)
	}()

	path := fmt.Sprintf("/api/v1/admin/tickets/%d/status", id)
	body := map[string]string{"action": "resolve", "result": "fixed"}
	assertServerError(t, ts.doAuth(t, http.MethodPatch, path, body))
	var current model.Ticket
	require.NoError(t, ts.DB.First(&current, id).Error)
	require.Equal(t, model.TicketStatusProcessing, current.Status)
	var records, audits int64
	require.NoError(t, ts.DB.Model(&model.TicketRecord{}).Where("ticket_id = ?", id).Count(&records).Error)
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action = ?", "ticket.resolve").Count(&audits).Error)
	require.Zero(t, records)
	require.Zero(t, audits)

	require.NoError(t, ts.DB.Exec("ALTER TABLE messages DROP CONSTRAINT fixture_no_resolved").Error)
	assertOK(t, ts.doAuth(t, http.MethodPatch, path, body))
	assertBadRequest(t, ts.doAuth(t, http.MethodPatch, path, body))
	var count int64
	require.NoError(t, ts.DB.Model(&model.Message{}).Where("related_id = ? AND type = ?", id, model.MessageTypeTicketResolved).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

// 并发扫描同一时限只新增一条消息，延后的时限可以再次提醒。
func TestAPI_Ticket_OverdueDeduplication(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	id := ts.seedTicket(t, "overdue", "fixture", "13800003014")
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", id).Update("deadline_at", now.Add(-time.Hour)).Error)
	service := func() *ticketdomain.TicketService {
		return ticketdomain.NewTicketService(ticketdomain.NewTicketRepo(ts.DB),
			audit.NewAuditService(audit.NewAuditRepo(ts.DB)), runtime.NewGormTxManager(ts.DB),
			message.NewMessageService(message.NewMessageRepo(ts.DB)), nil, nil)
	}
	require.NoError(t, ts.DB.Exec("ALTER TABLE messages ADD CONSTRAINT fixture_no_overdue CHECK (type <> 'ticket_overdue') NOT VALID").Error)
	defer func() {
		require.NoError(t, ts.DB.Exec("ALTER TABLE messages DROP CONSTRAINT IF EXISTS fixture_no_overdue").Error)
	}()
	sent, err := service().ScanOverdueTickets(t.Context(), now)
	require.NoError(t, err)
	require.Zero(t, sent)
	var unclaimed model.Ticket
	require.NoError(t, ts.DB.First(&unclaimed, id).Error)
	require.Nil(t, unclaimed.OverdueNotifiedDeadline)
	require.NoError(t, ts.DB.Exec("ALTER TABLE messages DROP CONSTRAINT fixture_no_overdue").Error)
	type result struct {
		sent int64
		err  error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			sent, err := service().ScanOverdueTickets(t.Context(), now)
			results <- result{sent, err}
		}()
	}
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.EqualValues(t, 1, first.sent+second.sent)
	require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", id).Update("deadline_at", now.Add(time.Minute)).Error)
	sent, err = service().ScanOverdueTickets(t.Context(), now)
	require.NoError(t, err)
	require.Zero(t, sent)
	sent, err = service().ScanOverdueTickets(t.Context(), now.Add(2*time.Minute))
	require.NoError(t, err)
	require.EqualValues(t, 1, sent)
	var count int64
	require.NoError(t, ts.DB.Model(&model.Message{}).Where("related_id = ? AND type = ?", id, model.MessageTypeTicketOverdue).Count(&count).Error)
	require.EqualValues(t, 2, count)
}

func TestAPI_Ticket_AdminClose(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "close test", "desc", "13800003015")
	// close 可从待处理(1)直接执行
	assertCode(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
		map[string]string{"action": "close", "result": "not needed"}), 0)
}

func TestAPI_Ticket_AdminCloseResolved(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "resolved no close", "desc", "13800003016")
	ts.DB.Exec("UPDATE tickets SET status = 4 WHERE id = $1", id)

	// 已解决不能再关闭
	assertBadRequest(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
		map[string]string{"action": "close", "result": "x"}))
}

type pauseAutoCloseAudit struct {
	audit.AuditWriter
	entered chan struct{}
}

func (a pauseAutoCloseAudit) WriteWithTx(ctx context.Context, tx *gorm.DB, operatorID int64, action, targetType string, targetID int64, detail string) error {
	if action == "ticket.auto_close" {
		close(a.entered)
		<-ctx.Done()
		return ctx.Err()
	}
	return a.AuditWriter.WriteWithTx(ctx, tx, operatorID, action, targetType, targetID, detail)
}

// 调度器停止发生在自动关闭已锁行、手动关闭正在等待时。
func TestAPI_Ticket_CancelAutoCloseWhileManualCloseWaits(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	id := ts.seedTicket(t, "concurrent close", "fixture", "13800003036")
	require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", id).Update("created_at", time.Now().Add(-8*24*time.Hour)).Error)
	writer := audit.NewAuditService(audit.NewAuditRepo(ts.DB))
	gate := pauseAutoCloseAudit{AuditWriter: writer, entered: make(chan struct{})}
	service := func(a audit.AuditWriter) *ticketdomain.TicketService {
		return ticketdomain.NewTicketService(ticketdomain.NewTicketRepo(ts.DB), a, runtime.NewGormTxManager(ts.DB),
			message.NewMessageService(message.NewMessageRepo(ts.DB)), nil, nil)
	}
	scheduler := runtime.NewScheduler(service(gate))
	scheduler.Start(ctx)
	defer scheduler.Stop()
	select {
	case <-gate.entered:
	case <-ctx.Done():
		t.Fatal("自动关闭没有进入事务检查点")
	}
	manual := make(chan error, 1)
	go func() {
		manual <- service(writer).UpdateStatus(ctx, id, ts.AdminID, request.UpdateTicketStatusRequest{Action: model.TicketActionClose})
	}()
	require.Eventually(t, func() bool {
		var waiting int64
		err := ts.DB.WithContext(ctx).Raw(
			`SELECT COUNT(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'UPDATE "tickets" SET %'`,
		).Scan(&waiting).Error
		return err == nil && waiting == 1
	}, 3*time.Second, 20*time.Millisecond)
	scheduler.Stop()
	select {
	case err := <-manual:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("取消自动关闭后，手动关闭仍未完成")
	}
	var closed model.Ticket
	require.NoError(t, ts.DB.First(&closed, id).Error)
	require.Equal(t, model.TicketStatusClosed, closed.Status)
	var actions []string
	require.NoError(t, ts.DB.Model(&model.TicketRecord{}).Where("ticket_id = ?", id).Pluck("action", &actions).Error)
	require.Equal(t, []string{"close"}, actions)
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("target_type = ? AND target_id = ? AND action IN ?", "ticket", id,
		[]string{"ticket.auto_close", "ticket.close"}).Pluck("action", &actions).Error)
	require.Equal(t, []string{"ticket.close"}, actions)
	var count int64
	require.NoError(t, ts.DB.Model(&model.Message{}).Where("related_id = ? AND type = ?", id, model.MessageTypeTicketClosed).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestAPI_Ticket_WithdrawnRemainsTerminal(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()
	ctx := t.Context()
	id := ts.seedTicket(t, "withdrawn close", "fixture", "13800003037")
	now := time.Now()
	require.NoError(t, ts.DB.Model(&model.Ticket{}).Where("id = ?", id).Updates(map[string]any{
		"created_at": now.Add(-8 * 24 * time.Hour), "deadline_at": now.Add(-time.Hour),
	}).Error)
	assertOK(t, ts.doReporter(t, http.MethodPost, fmt.Sprintf("/api/v1/portal/tickets/%d/withdraw", id), nil))
	assertBadRequest(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
		map[string]string{"action": "close"}))
	service := ticketdomain.NewTicketService(ticketdomain.NewTicketRepo(ts.DB), audit.NewAuditService(audit.NewAuditRepo(ts.DB)),
		runtime.NewGormTxManager(ts.DB), message.NewMessageService(message.NewMessageRepo(ts.DB)), nil, nil)
	closed, err := service.AutoClose(ctx, now.Add(-7*24*time.Hour))
	require.NoError(t, err)
	require.Zero(t, closed)
	notified, err := service.ScanOverdueTickets(ctx, now)
	require.NoError(t, err)
	require.Zero(t, notified)
	var current model.Ticket
	require.NoError(t, ts.DB.First(&current, id).Error)
	require.Equal(t, model.TicketStatusWithdrawn, current.Status)
}

func TestAPI_Ticket_AdminInvalidAction(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "invalid action", "desc", "13800003017")

	assertBadRequest(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
		map[string]string{"action": "nonexistent"}))
}

func TestAPI_Ticket_AdminInvalidTransition(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "bad transition", "desc", "13800003018")
	// 待处理(1) → resolve 不是有效转换（需要先 start）
	assertBadRequest(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
		map[string]string{"action": "resolve", "result": "x"}))
}

// ── Admin Records ────────────────────────────────────────

func TestAPI_Ticket_AdminAddRecord(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "add record", "desc", "13800003019")

	assertCode(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/tickets/%d/records", id),
		map[string]string{"action": "note", "content": "contacted user"}), 0)
}

func TestAPI_Ticket_AdminAddRecordInvalidAction(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "invalid record", "desc", "13800003020")

	assertBadRequest(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/tickets/%d/records", id),
		map[string]string{"action": "invalid_op", "content": "x"}))
}

func TestAPI_Ticket_AdminAddRecordMissingAction(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "record no action", "desc", "13800003021")

	assertBadRequest(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/tickets/%d/records", id),
		map[string]string{"content": "x"}))
}

// ── Knowledge Candidate ──────────────────────────────────

func TestAPI_Ticket_KnowledgeCandidate(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	kbID := ts.seedKB(t, "candidate-kb")
	id := ts.seedTicket(t, "vpn timeout for kb", "vpn issue details", "13800003022")

	assertCode(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/tickets/%d/knowledge-candidate", id),
		map[string]interface{}{"kb_id": kbID}), 0)
}

func TestAPI_Ticket_KnowledgeCandidateNoKB(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "candidate no kb", "desc", "13800003023")

	assertBadRequest(t, ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/tickets/%d/knowledge-candidate", id),
		map[string]interface{}{}))
}

// ── Portal Non-Owner ─────────────────────────────────────

func TestAPI_Ticket_PortalDetailNonOwner(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "portal detail non-owner", "test", "13800003024")

	// admin（非创建者）通过门户端查看 → 应拒绝
	assertForbidden(t, ts.doAuth(t, http.MethodGet, fmt.Sprintf("/api/v1/portal/tickets/%d", id), nil))
}

func TestAPI_Ticket_PortalSupplementNonOwner(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "supplement non-owner", "desc", "13800003025")
	ts.DB.Exec("UPDATE tickets SET status = 3 WHERE id = $1", id)

	// admin（非创建者）通过门户端补充 → 应拒绝
	assertForbidden(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/portal/tickets/%d/supplement", id),
		map[string]string{"content": "补充信息"}))
}

func TestAPI_Ticket_AdminRequestInfoLimit(t *testing.T) {
	ts := startAPITestServer(t)
	defer ts.close()

	id := ts.seedTicket(t, "request info limit", "desc", "13800003026")

	// 先转为处理中
	ts.DB.Exec("UPDATE tickets SET status = 2 WHERE id = $1", id)

	// 前 3 次 request_info 应成功
	for i := 0; i < 3; i++ {
		assertCode(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
			map[string]string{"action": "request_info", "result": fmt.Sprintf("round %d", i+1)}), 0)
		// request_info 后状态变为 3（需补充信息），模拟补充后重回处理中
		ts.DB.Exec("UPDATE tickets SET status = 2 WHERE id = $1", id)
	}

	// 第 4 次应拒绝（已达上限 3 次）
	assertBadRequest(t, ts.doAuth(t, http.MethodPatch, fmt.Sprintf("/api/v1/admin/tickets/%d/status", id),
		map[string]string{"action": "request_info", "result": "too many"}))
}
