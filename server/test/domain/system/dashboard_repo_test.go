//go:build integration

// Package repository_test 验证 DashboardRepo 数据访问层。
package system_test

import (
	"context"
	"testing"

	"cognik/internal/domain/system/dashboard"
	"cognik/test/shared/dbutil"

	"gorm.io/gorm"
)

func setupDashboardRepoTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := dbutil.Open(t)
	db.Exec(`INSERT INTO users (id, username, password_hash, real_name, phone, created_at, updated_at)
		VALUES (1, 'dash_test_user', 'hash', '看板测试', '13800000000', NOW(), NOW())
		ON CONFLICT (id) DO NOTHING`)
	if err := db.Exec(`INSERT INTO knowledge_bases (id, name, embedding_model, vector_dimension, created_at, updated_at)
		VALUES (1, 'dashboard test', '', 0, NOW(), NOW()) ON CONFLICT (id) DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}
	db.Exec("DELETE FROM tickets WHERE title LIKE 'test_dash_%'")
	db.Exec("DELETE FROM chat_sessions WHERE question LIKE 'test_dash_%'")
	db.Exec("DELETE FROM knowledge_articles WHERE title LIKE 'test_dash_%'")
	return db
}

func TestDashboardRepo_CountTodayTickets(t *testing.T) {
	db := setupDashboardRepoTestDB(t)
	repo := dashboard.NewDashboardRepo(db)
	ctx := context.Background()

	db.Exec(`INSERT INTO tickets (ticket_no, user_id, title, description, contact_phone, status, created_at, updated_at) VALUES
		('TK-DASH-001', 1, 'test_dash_today1', 'd', '13800000001', 1, NOW(), NOW()),
		('TK-DASH-002', 1, 'test_dash_today2', 'd', '13800000001', 2, NOW(), NOW())`)

	count, err := repo.CountTodayTickets(ctx)
	if err != nil {
		t.Fatalf("CountTodayTickets 失败: %v", err)
	}
	if count < 2 {
		t.Errorf("期望 count>=2, 实际 %d", count)
	}
}

func TestDashboardRepo_CountByStatus(t *testing.T) {
	db := setupDashboardRepoTestDB(t)
	repo := dashboard.NewDashboardRepo(db)
	ctx := context.Background()

	db.Exec(`INSERT INTO tickets (ticket_no, user_id, title, description, contact_phone, status, created_at, updated_at) VALUES
		('TK-DASH-S1', 1, 'test_dash_stat1', 'd', '13800000001', 1, NOW(), NOW()),
		('TK-DASH-S2', 1, 'test_dash_stat2', 'd', '13800000001', 1, NOW(), NOW()),
		('TK-DASH-S3', 1, 'test_dash_stat3', 'd', '13800000001', 2, NOW(), NOW())`)

	count1, err := repo.CountByStatus(ctx, 1)
	if err != nil {
		t.Fatalf("CountByStatus 1 失败: %v", err)
	}
	if count1 < 2 {
		t.Errorf("status=1: 期望 count>=2, 实际 %d", count1)
	}

	count2, err := repo.CountByStatus(ctx, 2)
	if err != nil {
		t.Fatalf("CountByStatus 2 失败: %v", err)
	}
	if count2 < 1 {
		t.Errorf("status=2: 期望 count>=1, 实际 %d", count2)
	}
}

func TestDashboardRepo_CountTodayChats(t *testing.T) {
	db := setupDashboardRepoTestDB(t)
	repo := dashboard.NewDashboardRepo(db)
	ctx := context.Background()

	db.Exec(`INSERT INTO chat_sessions (kb_id, user_id, question, answer, confidence, created_at)
		VALUES (1, 1, 'test_dash_chat1', 'answer1', 0.8, NOW()), (1, 1, 'test_dash_chat2', 'answer2', 0.6, NOW())`)

	count, err := repo.CountTodayChats(ctx)
	if err != nil {
		t.Fatalf("CountTodayChats 失败: %v", err)
	}
	if count < 2 {
		t.Errorf("期望 count>=2, 实际 %d", count)
	}
}

func TestDashboardRepo_CountKnowledgeArticles(t *testing.T) {
	db := setupDashboardRepoTestDB(t)
	repo := dashboard.NewDashboardRepo(db)
	ctx := context.Background()

	db.Exec(`INSERT INTO knowledge_articles (kb_id, title, content, status, created_at, updated_at)
		VALUES (1, 'test_dash_art1', 'c1', 1, NOW(), NOW()), (1, 'test_dash_art2', 'c2', 2, NOW(), NOW())`)

	count, err := repo.CountKnowledgeArticles(ctx)
	if err != nil {
		t.Fatalf("CountKnowledgeArticles 失败: %v", err)
	}
	if count < 2 {
		t.Errorf("期望 count>=2, 实际 %d", count)
	}
}

func TestDashboardRepo_GetTicketTrends(t *testing.T) {
	db := setupDashboardRepoTestDB(t)
	repo := dashboard.NewDashboardRepo(db)
	ctx := context.Background()

	db.Exec(`INSERT INTO tickets (ticket_no, user_id, title, description, contact_phone, status, created_at, updated_at)
		VALUES ('TK-DASH-T1', 1, 'test_dash_trend', 'd', '13800000001', 1, NOW(), NOW())`)

	points, err := repo.GetTicketTrends(ctx,
		"2000-01-01", "2099-12-31", "day")
	if err != nil {
		t.Fatalf("GetTicketTrends 失败: %v", err)
	}
	if len(points) == 0 {
		t.Error("期望至少 1 个数据点")
	}
}

func TestDashboardRepo_GetChatTrends(t *testing.T) {
	db := setupDashboardRepoTestDB(t)
	repo := dashboard.NewDashboardRepo(db)
	ctx := context.Background()

	db.Exec(`INSERT INTO chat_sessions (kb_id, user_id, question, answer, created_at)
		VALUES (1, 1, 'test_dash_chattrend', 'a', NOW())`)

	points, err := repo.GetChatTrends(ctx,
		"2000-01-01", "2099-12-31", "day")
	if err != nil {
		t.Fatalf("GetChatTrends 失败: %v", err)
	}
	if len(points) == 0 {
		t.Error("期望至少 1 个数据点")
	}
}

func TestDashboardRepo_GetTicketTrends_Week(t *testing.T) {
	db := setupDashboardRepoTestDB(t)
	repo := dashboard.NewDashboardRepo(db)
	ctx := context.Background()

	db.Exec(`INSERT INTO tickets (ticket_no, user_id, title, description, contact_phone, status, created_at, updated_at)
		VALUES ('TK-DASH-W1', 1, 'test_dash_weekt', 'd', '13800000001', 1, NOW(), NOW())`)

	points, err := repo.GetTicketTrends(ctx,
		"2000-01-01", "2099-12-31", "week")
	if err != nil {
		t.Fatalf("GetTicketTrends week 失败: %v", err)
	}
	if len(points) == 0 {
		t.Error("期望至少 1 个数据点")
	}
}
