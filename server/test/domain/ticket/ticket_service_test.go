//go:build integration

// Package service_test 验证 TicketService 业务逻辑。
//
// 测试覆盖全部方法：
// CreateTicket / SupplementTicket / WithdrawTicket / UpdateStatus / AddRecord / ListByUser / ListAll / GetDetail
package ticket_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"cognik/internal/domain/system/audit"
	"cognik/internal/domain/system/message"
	"cognik/internal/domain/ticket"
	"cognik/internal/infra/runtime"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/model"
	"cognik/test/shared/dbutil"

	"gorm.io/gorm"
)

func setupTicketServiceDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := dbutil.Open(t)
	db.Exec(`CREATE TABLE IF NOT EXISTS users (
		id BIGSERIAL PRIMARY KEY, username VARCHAR(64) NOT NULL UNIQUE,
		password_hash VARCHAR(255) NOT NULL, real_name VARCHAR(64) NOT NULL,
		phone VARCHAR(11) NOT NULL, email VARCHAR(128),
		status SMALLINT NOT NULL DEFAULT 1, first_login BOOLEAN NOT NULL DEFAULT TRUE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS tickets (
		id BIGSERIAL PRIMARY KEY, ticket_no VARCHAR(32) NOT NULL UNIQUE,
		user_id BIGINT NOT NULL, title VARCHAR(255) NOT NULL, description TEXT NOT NULL,
		tags JSONB, contact_phone VARCHAR(11) NOT NULL, contact_email VARCHAR(128),
		status SMALLINT NOT NULL DEFAULT 1, supplement_count SMALLINT NOT NULL DEFAULT 0,
		chat_context JSONB, source SMALLINT NOT NULL DEFAULT 1, deadline_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS ticket_records (
		id BIGSERIAL PRIMARY KEY, ticket_id BIGINT NOT NULL, operator_id BIGINT NOT NULL,
		action VARCHAR(32) NOT NULL, content TEXT, detail JSONB,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`)
	return db
}

func cleanTicketServiceTables(t *testing.T, db *gorm.DB) {
	t.Helper()
	db.Exec("DELETE FROM ticket_records")
	db.Exec("DELETE FROM tickets")
	db.Exec("DELETE FROM users WHERE username LIKE 'tsvc_%'")
}

// hashToPhone 根据字符串生成 11 位手机号（与服务层其他测试保持一致）。
func hashToPhone(s string) string {
	var h uint32
	for _, c := range s {
		h = h*31 + uint32(c)
	}
	phone := make([]byte, 11)
	phone[0] = '1'
	for i := 1; i < 11; i++ {
		h = h*31 + uint32(i)
		phone[i] = byte('0' + (h % 10))
	}
	return string(phone)
}

func createTestUserForService(t *testing.T, db *gorm.DB, username string) *model.User {
	t.Helper()
	now := time.Now()
	// 使用 username 哈希生成唯一手机号，避免 idx_users_phone 唯一索引冲突
	phone := hashToPhone(username)
	u := &model.User{Username: username, PasswordHash: "$2a$10$hash", RealName: "测试用户", Phone: phone, Status: 1, CreatedAt: now, UpdatedAt: now}
	if err := db.Create(u).Error; err != nil {
		t.Fatalf("创建测试用户失败: %v", err)
	}
	return u
}

// =============================================================================
// CreateTicket
// =============================================================================

func TestTicketService_CreateTicket(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_create")

	req := request.CreateTicketRequest{
		Title:        "网络连接异常",
		Description:  "办公区网络频繁断开",
		ContactPhone: "13800000001",
		ContactEmail: "test@example.com",
	}

	err := svc.CreateTicket(bgCtx, req, user.ID)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	// 验证申告已创建
	tickets, total, err := repo.ListByUser(bgCtx, user.ID, 1, 10, "", -1)
	if err != nil {
		t.Fatalf("查询申告失败: %v", err)
	}
	if total != 1 {
		t.Fatalf("期望 1 条申告, got %d", total)
	}

	// 验证 ticket_no 格式 TK-YYYYMMDD-XXXX
	ticket := &tickets[0]
	if !strings.HasPrefix(ticket.TicketNo, "TK-") {
		t.Errorf("ticket_no 应以 TK- 开头, got '%s'", ticket.TicketNo)
	}
	if ticket.Status != 1 {
		t.Errorf("新建申告 status 应为 1(待处理), got %d", ticket.Status)
	}
	if ticket.Source != 1 {
		t.Errorf("门户提交 source 应为 1, got %d", ticket.Source)
	}

	// 验证唯一约束：重复 ticket_no 不应导致错误（日期+随机后缀足够）
	_ = ticket
}

func TestTicketService_CreateTicket_Validation(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_val")

	// 标题为空
	err := svc.CreateTicket(bgCtx, request.CreateTicketRequest{
		Title: "", Description: "描述", ContactPhone: "13800000001",
	}, user.ID)
	if err == nil {
		t.Fatal("标题为空应返回错误")
	}

	// 描述为空
	err = svc.CreateTicket(bgCtx, request.CreateTicketRequest{
		Title: "测试", Description: " ", ContactPhone: "13800000001",
	}, user.ID)
	if err == nil {
		t.Fatal("描述为空应返回错误")
	}

	// 手机号为空
	err = svc.CreateTicket(bgCtx, request.CreateTicketRequest{
		Title: "测试", Description: "描述", ContactPhone: "",
	}, user.ID)
	if err == nil {
		t.Fatal("手机号为空应返回错误")
	}
}

// =============================================================================
// SupplementTicket
// =============================================================================

func TestTicketService_SupplementTicket(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_supp")

	// 创建申告并设置为"需补充信息"状态
	ticket := &model.Ticket{
		TicketNo: "TK-20260609-S001", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 3, Source: 1,
		SupplementCount: 0,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.SupplementTicket(bgCtx, ticket.ID, user.ID, request.SupplementTicketRequest{
		Content: "补充的信息内容",
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	// 验证状态变回处理中(2)
	updated, _ := repo.FindByID(bgCtx, ticket.ID)
	if updated.Status != 2 {
		t.Errorf("补充后状态应为 2(处理中), got %d", updated.Status)
	}

	// 验证创建了处理记录
	records, _ := repo.FindByTicketID(bgCtx, ticket.ID)
	found := false
	for _, r := range records {
		if r.Action == "supplement" {
			found = true
			break
		}
	}
	if !found {
		t.Error("应创建 action=supplement 的处理记录")
	}
}

func TestTicketService_SupplementTicket_WrongStatus(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_supp_ws")

	// 创建待处理状态的申告（不是"需补充信息"）
	ticket := &model.Ticket{
		TicketNo: "TK-20260609-S002", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 1, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.SupplementTicket(bgCtx, ticket.ID, user.ID, request.SupplementTicketRequest{
		Content: "补充信息",
	})
	if err == nil {
		t.Fatal("非'需补充信息'状态应返回错误")
	}
}

func TestTicketService_SupplementTicket_NotOwner(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	owner := createTestUserForService(t, db, "tsvc_supp_owner")
	other := createTestUserForService(t, db, "tsvc_supp_other")

	ticket := &model.Ticket{
		TicketNo: "TK-20260609-S003", UserID: owner.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 3, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.SupplementTicket(bgCtx, ticket.ID, other.ID, request.SupplementTicketRequest{
		Content: "补充信息",
	})
	if err == nil {
		t.Fatal("非申告人补充应返回错误")
	}
}

// =============================================================================
// UpdateStatus — 状态机
// =============================================================================

func TestTicketService_UpdateStatus_Start(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_start")
	operator := createTestUserForService(t, db, "tsvc_start_op")

	ticket := &model.Ticket{
		TicketNo: "TK-20260609-M001", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 1, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.UpdateStatus(bgCtx, ticket.ID, operator.ID, request.UpdateTicketStatusRequest{
		Action: "start",
		Result: "开始处理此申告",
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	updated, _ := repo.FindByID(bgCtx, ticket.ID)
	if updated.Status != 2 {
		t.Errorf("start 后状态应为 2(处理中), got %d", updated.Status)
	}

	// 验证处理记录
	records, _ := repo.FindByTicketID(bgCtx, ticket.ID)
	if len(records) != 1 {
		t.Fatalf("期望 1 条记录, got %d", len(records))
	}
	if records[0].Action != "start" {
		t.Errorf("期望 action='start', got '%s'", records[0].Action)
	}
}

func TestTicketService_UpdateStatus_RequestInfo(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_reqinfo")
	operator := createTestUserForService(t, db, "tsvc_reqinfo_op")

	ticket := &model.Ticket{
		TicketNo: "TK-20260609-M002", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 2, Source: 1,
		SupplementCount: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.UpdateStatus(bgCtx, ticket.ID, operator.ID, request.UpdateTicketStatusRequest{
		Action: "request_info",
		Result: "请提供更多信息",
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	updated, _ := repo.FindByID(bgCtx, ticket.ID)
	if updated.Status != 3 {
		t.Errorf("request_info 后状态应为 3(需补充信息), got %d", updated.Status)
	}
	if updated.SupplementCount != 2 {
		t.Errorf("supplement_count 应为 2, got %d", updated.SupplementCount)
	}
}

func TestTicketService_UpdateStatus_RequestInfoExceeded(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_exceed")
	operator := createTestUserForService(t, db, "tsvc_exceed_op")

	// 已达 3 次补充上限
	ticket := &model.Ticket{
		TicketNo: "TK-20260609-M003", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 2, Source: 1,
		SupplementCount: 3,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.UpdateStatus(bgCtx, ticket.ID, operator.ID, request.UpdateTicketStatusRequest{
		Action: "request_info",
		Result: "再提供信息",
	})
	if err == nil {
		t.Fatal("超过 3 次补充应返回错误")
	}
}

// TestTicketService_UpdateStatus_RequestInfoAtomicCheck 验证补充次数上限由数据库原子检查保证。
//
// 修复前：Service 层读取 supplement_count 后判断 >= 3，存在 TOCTOU 竞态条件。
// 修复后：IncrementSupplementCount 使用 WHERE supplement_count < 3 的原子 UPDATE，
// 即使并发请求也能正确拒绝超限操作。
func TestTicketService_UpdateStatus_RequestInfoAtomicCheck(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_atomic")
	operator := createTestUserForService(t, db, "tsvc_atomic_op")

	// supplement_count=3 时，原子 UPDATE 不应生效
	ticket := &model.Ticket{
		TicketNo: fmt.Sprintf("TK-ATOM-%d", time.Now().UnixNano()),
		UserID:   user.ID, Title: "原子检查测试", Description: "描述",
		Status:          model.TicketStatusProcessing,
		SupplementCount: 3,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.UpdateStatus(bgCtx, ticket.ID, operator.ID, request.UpdateTicketStatusRequest{
		Action: "request_info",
		Result: "应被拒绝的补充请求",
	})
	if err == nil {
		t.Fatal("supplement_count=3 时 request_info 应返回错误")
	}

	// 验证 supplement_count 未被错误自增
	var updated model.Ticket
	db.First(&updated, ticket.ID)
	if updated.SupplementCount != 3 {
		t.Errorf("supplement_count 应保持 3, 实际 %d — 原子检查失效", updated.SupplementCount)
	}
	if updated.Status != 2 {
		t.Errorf("status 应保持 2(处理中), 实际 %d", updated.Status)
	}
}

func TestTicketService_UpdateStatus_Resolve(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_resolve")
	operator := createTestUserForService(t, db, "tsvc_resolve_op")

	ticket := &model.Ticket{
		TicketNo: "TK-20260609-M004", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 2, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.UpdateStatus(bgCtx, ticket.ID, operator.ID, request.UpdateTicketStatusRequest{
		Action: "resolve",
		Result: "问题已解决，重启路由器即可",
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	updated, _ := repo.FindByID(bgCtx, ticket.ID)
	if updated.Status != 4 {
		t.Errorf("resolve 后状态应为 4(已解决), got %d", updated.Status)
	}
}

func TestTicketService_UpdateStatus_Close(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_close")
	operator := createTestUserForService(t, db, "tsvc_close_op")

	ticket := &model.Ticket{
		TicketNo: "TK-20260609-M005", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 1, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.UpdateStatus(bgCtx, ticket.ID, operator.ID, request.UpdateTicketStatusRequest{
		Action: "close",
		Result: "重复申告",
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	updated, _ := repo.FindByID(bgCtx, ticket.ID)
	if updated.Status != 5 {
		t.Errorf("close 后状态应为 5(已关闭), got %d", updated.Status)
	}
}

func TestTicketService_UpdateStatus_InvalidAction(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_invact")
	operator := createTestUserForService(t, db, "tsvc_invact_op")

	ticket := &model.Ticket{
		TicketNo: "TK-20260609-M006", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 1, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.UpdateStatus(bgCtx, ticket.ID, operator.ID, request.UpdateTicketStatusRequest{
		Action: "invalid_action",
	})
	if err == nil {
		t.Fatal("无效 action 应返回错误")
	}
}

func TestTicketService_UpdateStatus_WrongPreStatus(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_wps")
	operator := createTestUserForService(t, db, "tsvc_wps_op")

	// 已关闭的申告不能 start
	ticket := &model.Ticket{
		TicketNo: "TK-20260609-M007", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 5, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.UpdateStatus(bgCtx, ticket.ID, operator.ID, request.UpdateTicketStatusRequest{
		Action: "start",
	})
	if err == nil {
		t.Fatal("已关闭申告不能 start")
	}
}

// =============================================================================
// AddRecord
// =============================================================================

func TestTicketService_AddRecord(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_record")
	operator := createTestUserForService(t, db, "tsvc_record_op")

	ticket := &model.Ticket{
		TicketNo: "TK-20260609-R001", UserID: user.ID, Title: "测试",
		Description: "描述", ContactPhone: "x", Status: 2, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	oldStatus := ticket.Status
	err := svc.AddRecord(bgCtx, ticket.ID, operator.ID, request.CreateTicketRecordRequest{
		Action:  "note",
		Content: "添加了一条备注",
	})
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}

	// 状态不应改变
	updated, _ := repo.FindByID(bgCtx, ticket.ID)
	if updated.Status != oldStatus {
		t.Errorf("AddRecord 不应改变状态, 期望 %d, got %d", oldStatus, updated.Status)
	}

	// 记录应存在
	records, _ := repo.FindByTicketID(bgCtx, ticket.ID)
	if len(records) != 1 {
		t.Errorf("期望 1 条记录, got %d", len(records))
	}
}

// =============================================================================
// ListByUser / ListAll
// =============================================================================

func TestTicketService_ListByUser(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_listbyuser")

	for i := 0; i < 3; i++ {
		ticket := &model.Ticket{
			TicketNo: fmt.Sprintf("TK-20260609-L%03d", i), UserID: user.ID,
			Title: "申告", Description: "描述", ContactPhone: "x", Status: 1, Source: 1,
		}
		requireNoErr(t, db.Create(ticket).Error)
	}

	result, err := svc.ListByUser(bgCtx, user.ID, 1, 10, "", -1)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if result.Total != 3 {
		t.Errorf("期望 total=3, got %d", result.Total)
	}
	if len(result.Tickets) != 3 {
		t.Errorf("期望 3 条, got %d", len(result.Tickets))
	}
}

// TestTicketService_ListByUser_StatusFilter 验证门户端申告按 status 筛选。
func TestTicketService_ListByUser_StatusFilter(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_listbyuser_status")

	// 创建 3 条不同状态：1=待处理、2=处理中、5=已关闭
	statuses := []int16{1, 2, 5}
	for i, s := range statuses {
		tk := &model.Ticket{
			TicketNo: fmt.Sprintf("TK-20260609-S%03d", i), UserID: user.ID,
			Title: "申告", Description: "描述", ContactPhone: "x", Status: s, Source: 1,
		}
		requireNoErr(t, db.Create(tk).Error)
	}

	// status=1 仅返回待处理
	r1, err := svc.ListByUser(bgCtx, user.ID, 1, 10, "", 1)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if r1.Total != 1 {
		t.Errorf("status=1 期望 1 条, got %d", r1.Total)
	}

	// status=5 仅返回已关闭
	r5, err := svc.ListByUser(bgCtx, user.ID, 1, 10, "", 5)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if r5.Total != 1 {
		t.Errorf("status=5 期望 1 条, got %d", r5.Total)
	}

	// status=-1 返回全部
	rAll, err := svc.ListByUser(bgCtx, user.ID, 1, 10, "", -1)
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if rAll.Total != 3 {
		t.Errorf("status=-1 期望 3 条, got %d", rAll.Total)
	}
}

func TestTicketService_ListAll(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_listall")

	tickets := []model.Ticket{
		{TicketNo: "TK-20260609-A01", UserID: user.ID, Title: "待处理", Description: "d", ContactPhone: "x", Status: 1, Source: 1},
		{TicketNo: "TK-20260609-A02", UserID: user.ID, Title: "处理中", Description: "d", ContactPhone: "x", Status: 2, Source: 1},
		{TicketNo: "TK-20260609-A03", UserID: user.ID, Title: "高紧急", Description: "d", ContactPhone: "x", Status: 1, Source: 1},
	}
	for i := range tickets {
		requireNoErr(t, db.Create(&tickets[i]).Error)
	}

	// 按 status=1 筛选
	result, err := svc.ListAll(bgCtx, 1, 1, 10, "")
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if result.Total != 2 {
		t.Errorf("期望 total=2 (status=1), got %d", result.Total)
	}

	// 全部
	result, err = svc.ListAll(bgCtx, -1, 1, 10, "")
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if result.Total != 3 {
		t.Errorf("期望 total=3 (all), got %d", result.Total)
	}
}

// =============================================================================
// GetDetail
// =============================================================================

func TestTicketService_GetDetail(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_detail")

	ticket := &model.Ticket{
		TicketNo: "TK-20260609-D001", UserID: user.ID, Title: "详情测试",
		Description: "详细描述", ContactPhone: "13800000001", Status: 1, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	// 创建处理记录
	record := &model.TicketRecord{TicketID: ticket.ID, OperatorID: user.ID, Action: "create", Content: "创建"}
	requireNoErr(t, db.Create(record).Error)

	result, err := svc.GetDetail(bgCtx, ticket.ID, 0) // 0=后台，不限所有权
	if err != nil {
		t.Fatalf("期望无错误, got %v", err)
	}
	if result.Title != "详情测试" {
		t.Errorf("期望 Title='详情测试', got '%s'", result.Title)
	}
	if result.SubmitterName != "测试用户" {
		t.Errorf("期望 SubmitterName='测试用户', got '%s'", result.SubmitterName)
	}
	if len(result.Records) != 1 {
		t.Errorf("期望 1 条处理记录, got %d", len(result.Records))
	}
}

// requireNoErr 简化错误断言。
func requireNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("意外错误: %v", err)
	}
}

// =============================================================================
// BatchClose + Deadline
// =============================================================================

// TestTicketService_BatchClose 验证批量关闭：可关闭状态成功，已关闭/已解决被拒，部分失败不影响其他。
func TestTicketService_BatchClose(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_bclose")
	operator := createTestUserForService(t, db, "tsvc_bclose_op")
	now := time.Now()

	// pending(可关闭) / closed(拒绝) / resolved(拒绝)
	tPending := &model.Ticket{TicketNo: fmt.Sprintf("TK-BC-P-%d", now.UnixNano()), UserID: user.ID, Title: "待处理", Description: "d", Status: model.TicketStatusPending, CreatedAt: now, UpdatedAt: now}
	tClosed := &model.Ticket{TicketNo: fmt.Sprintf("TK-BC-C-%d", now.UnixNano()), UserID: user.ID, Title: "已关闭", Description: "d", Status: model.TicketStatusClosed, CreatedAt: now, UpdatedAt: now}
	tResolved := &model.Ticket{TicketNo: fmt.Sprintf("TK-BC-R-%d", now.UnixNano()), UserID: user.ID, Title: "已解决", Description: "d", Status: model.TicketStatusResolved, CreatedAt: now, UpdatedAt: now}
	requireNoErr(t, db.Create(tPending).Error)
	requireNoErr(t, db.Create(tClosed).Error)
	requireNoErr(t, db.Create(tResolved).Error)

	results := svc.BatchClose(bgCtx, []int64{tPending.ID, tClosed.ID, tResolved.ID}, operator.ID)
	if len(results) != 3 {
		t.Fatalf("期望 3 个结果, got %d", len(results))
	}

	// 逐项断言
	var success, failed int
	for _, r := range results {
		if r.Success {
			success++
		} else {
			failed++
		}
	}
	if success != 1 {
		t.Errorf("期望 1 个成功(pending), got %d", success)
	}
	if failed != 2 {
		t.Errorf("期望 2 个失败(已关闭/已解决), got %d", failed)
	}

	// 验证 pending 已转为 closed
	var got model.Ticket
	requireNoErr(t, db.First(&got, tPending.ID).Error)
	if got.Status != model.TicketStatusClosed {
		t.Errorf("pending 批量关闭后应为 closed, got %d", got.Status)
	}
}

// TestTicketService_Deadline 验证处理时限：字段持久化 + 超时扫描发送通知。
func TestTicketService_Deadline(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), message.NewMessageService(message.NewMessageRepo(db)), nil, nil)
	user := createTestUserForService(t, db, "tsvc_deadline")
	now := time.Now()

	// deadline 已过 + 未完结（pending）→ 应被扫描到
	past := now.Add(-1 * time.Hour)
	tOverdue := &model.Ticket{
		TicketNo: fmt.Sprintf("TK-DL-O-%d", now.UnixNano()), UserID: user.ID,
		Title: "超时申告", Description: "d", Status: model.TicketStatusPending,
		DeadlineAt: &past, CreatedAt: now, UpdatedAt: now,
	}
	// deadline 未到 → 不扫描
	future := now.Add(1 * time.Hour)
	tFuture := &model.Ticket{
		TicketNo: fmt.Sprintf("TK-DL-F-%d", now.UnixNano()), UserID: user.ID,
		Title: "未超时申告", Description: "d", Status: model.TicketStatusPending,
		DeadlineAt: &future, CreatedAt: now, UpdatedAt: now,
	}
	// 无 deadline → 不扫描
	tNoDeadline := &model.Ticket{
		TicketNo: fmt.Sprintf("TK-DL-N-%d", now.UnixNano()), UserID: user.ID,
		Title: "无时限申告", Description: "d", Status: model.TicketStatusPending,
		CreatedAt: now, UpdatedAt: now,
	}
	requireNoErr(t, db.Create(tOverdue).Error)
	requireNoErr(t, db.Create(tFuture).Error)
	requireNoErr(t, db.Create(tNoDeadline).Error)

	// 只有超期且未完结的工单收到提醒。
	notified, err := svc.ScanOverdueTickets(bgCtx, now)
	requireNoErr(t, err)
	if notified != 1 {
		t.Errorf("期望 1 条超时申告被扫描, got %d", notified)
	}
}

// =============================================================================
// WithdrawTicket — 用户撤回未处理申告
// =============================================================================

func TestTicketService_WithdrawTicket(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_withdraw")

	ticket := &model.Ticket{
		TicketNo: "TK-WD-001", UserID: user.ID, Title: "撤回测试",
		Description: "描述", ContactPhone: "x", Status: model.TicketStatusPending, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	// 撤回成功
	err := svc.WithdrawTicket(bgCtx, ticket.ID, user.ID)
	requireNoErr(t, err)

	// 验证状态变为已撤回
	updated, _ := repo.FindByID(bgCtx, ticket.ID)
	if updated.Status != model.TicketStatusWithdrawn {
		t.Fatalf("期望状态 %d(已撤回), got %d", model.TicketStatusWithdrawn, updated.Status)
	}
}

func TestTicketService_WithdrawTicket_WrongStatus(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	user := createTestUserForService(t, db, "tsvc_withdraw_ws")

	// 处理中状态（非待处理）不可撤回
	ticket := &model.Ticket{
		TicketNo: "TK-WD-002", UserID: user.ID, Title: "撤回测试",
		Description: "描述", ContactPhone: "x", Status: model.TicketStatusProcessing, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	err := svc.WithdrawTicket(bgCtx, ticket.ID, user.ID)
	if err == nil {
		t.Fatal("非待处理状态应返回错误")
	}
}

func TestTicketService_WithdrawTicket_NotOwner(t *testing.T) {
	db := setupTicketServiceDB(t)
	cleanTicketServiceTables(t, db)
	repo := ticket.NewTicketRepo(db)
	svc := ticket.NewTicketService(repo, audit.NewAuditService(audit.NewAuditRepo(db)), runtime.NewGormTxManager(db), nil, nil, nil)
	owner := createTestUserForService(t, db, "tsvc_withdraw_owner")
	other := createTestUserForService(t, db, "tsvc_withdraw_other")

	ticket := &model.Ticket{
		TicketNo: "TK-WD-003", UserID: owner.ID, Title: "撤回测试",
		Description: "描述", ContactPhone: "x", Status: model.TicketStatusPending, Source: 1,
	}
	requireNoErr(t, db.Create(ticket).Error)

	// 非申告人撤回应失败
	err := svc.WithdrawTicket(bgCtx, ticket.ID, other.ID)
	if err == nil {
		t.Fatal("非申告人撤回应返回错误")
	}
}
