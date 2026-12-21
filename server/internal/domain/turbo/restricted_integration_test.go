//go:build integration

package turbo

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/domain/system/audit"
	systemconfig "cognik/internal/domain/system/config"
	"cognik/internal/domain/ticket"
	"cognik/internal/infra/runtime"
	"cognik/internal/shared/dto/request"
	"cognik/internal/shared/model"
	"cognik/test/shared/dbutil"

	"github.com/stretchr/testify/require"
)

// 已排队的受限任务必须在调用外部依赖前停止，不能覆盖已发布版本。
func TestRestrictedTicketLifecycle(t *testing.T) {
	db := dbutil.Open(t).Begin()
	require.NoError(t, db.Error)
	defer db.Rollback()
	ctx := t.Context()
	writer := audit.NewAuditService(audit.NewAuditRepo(db))
	mode := systemconfig.NewTurboMode(db, writer)
	require.NoError(t, mode.Set(ctx, 0, true))
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(db), writer, nil, nil, nil, nil)
	c := NewCurator(db, mode, tickets, nil, nil)
	r := NewResearcher(db, mode, tickets, nil, nil, nil, nil)
	user := model.User{Username: "scope-test", Phone: "13900009991"}
	require.NoError(t, db.Create(&user).Error)
	kb := model.KnowledgeBase{Name: "范围测试", RAGWorkspaceSlug: "scope-test"}
	require.NoError(t, db.Create(&kb).Error)
	article := model.KnowledgeArticle{KBID: kb.ID, Title: "原文", Content: "保留原文", Status: model.ArticleStatusPublished, ProcessStatus: "completed", ProcessingVersion: 3}
	require.NoError(t, db.Create(&article).Error)
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	const address = "https://docs.example.org/rules"
	evidence, err := json.Marshal([]ResearchSource{{URL: address, Body: article.Content, Version: &SourceVersion{RequestedURL: address, PageSHA256: pageDigest(article.Content)}}})
	require.NoError(t, err)
	for _, stage := range []string{"review", "approved", "source", "revision"} {
		item := model.Ticket{
			UserID: user.ID, TicketNo: "scope-" + stage, Title: "如何申请年假？", Description: "核查条件",
			Source: model.TicketSourceTurbo, RelatedArticleID: &article.ID, RelatedKBID: &kb.ID,
			Status: model.TicketStatusResolved, TurboReview: reviewIndexed, TurboArticleVersion: 3,
			TurboClaim: "expired", TurboReadyAt: &past, TurboEvidence: evidence,
		}
		switch stage {
		case "review", "approved":
			item.Status = model.TicketStatusProcessing
			item.TurboReview = ""
			if stage == "approved" {
				item.TurboReview = reviewApproved
			}
		case "revision":
			item.TurboReadyAt = &future
			item.TurboRevisionAt = &past
			item.TurboRevision = []byte("{}")
			item.TurboSourceState = "changed"
		}
		require.NoError(t, db.Create(&item).Error)
		for range 2 {
			require.NoError(t, c.ProcessOne(ctx))
			require.NoError(t, r.CheckOneSourceSet(ctx))
			require.NoError(t, c.PublishOneRevision(ctx))
		}
		var saved model.Ticket
		require.NoError(t, db.First(&saved, item.ID).Error)
		require.Empty(t, saved.TurboClaim)
		require.Nil(t, saved.TurboReadyAt)
		require.Nil(t, saved.TurboRevisionAt)
		if stage == "review" || stage == "approved" {
			require.Equal(t, reviewNeedsAttention, saved.TurboReview)
		} else {
			require.Equal(t, "restricted", saved.TurboSourceState)
		}
		var n int64
		require.NoError(t, db.Model(&model.TicketRecord{}).Where("ticket_id=? AND action=?", item.ID, "turbo_needs_attention").Count(&n).Error)
		require.Equal(t, int64(1), n)
		require.NoError(t, db.Model(&model.AuditLog{}).Where("target_type=? AND target_id=? AND action IN ?", "ticket", item.ID, []string{"ticket.turbo.source_restricted", "ticket.turbo.needs_attention"}).Count(&n).Error)
		require.Equal(t, int64(1), n)
	}
	var current model.KnowledgeArticle
	require.NoError(t, db.First(&current, article.ID).Error)
	require.Equal(t, article.Content, current.Content)
	require.Equal(t, article.Status, current.Status)
	require.Equal(t, article.ProcessingVersion, current.ProcessingVersion)
}

// 人工要求补充后，即使状态重新变为处理中，旧代理也不能继续提交。
func TestManualSupplementInvalidatesClaim(t *testing.T) {
	db := dbutil.Open(t).Begin()
	require.NoError(t, db.Error)
	defer db.Rollback()
	ctx := t.Context()
	writer := audit.NewAuditService(audit.NewAuditRepo(db))
	mode := systemconfig.NewTurboMode(db, writer)
	require.NoError(t, mode.Set(ctx, 0, true))
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(db), writer, runtime.NewGormTxManager(db), nil, nil, nil)
	c := NewCurator(db, mode, tickets, nil, nil)
	r := NewResearcher(db, mode, tickets, nil, nil, nil, nil)
	user := model.User{Username: "manual-test", Phone: "13900009992"}
	require.NoError(t, db.Create(&user).Error)
	kb := model.KnowledgeBase{Name: "接管测试", RAGWorkspaceSlug: "manual-test"}
	require.NoError(t, db.Create(&kb).Error)
	article := model.KnowledgeArticle{KBID: kb.ID, Title: "文档", Content: "原稿", Status: model.ArticleStatusDraft}
	require.NoError(t, db.Create(&article).Error)
	t.Run("edit", func(t *testing.T) {
		item := model.Ticket{UserID: user.ID, TicketNo: "manual-edit", Title: "初始问题", Description: "待调研", Source: model.TicketSourceTurbo,
			RelatedKBID: &kb.ID, Status: model.TicketStatusProcessing, TurboClaim: "old-edit", TurboAttempts: maxResearchAttempts}
		require.NoError(t, db.Create(&item).Error)
		require.NoError(t, tickets.UpdateTicket(ctx, item.ID, user.ID, request.UpdateTicketRequest{Title: "新问题"}))
		next, err := r.claim(ctx)
		require.NoError(t, err)
		require.NotNil(t, next)
		require.Equal(t, "新问题", next.Title)
		require.EqualValues(t, 1, next.TurboAttempts)
		require.NotEqual(t, item.TurboClaim, next.TurboClaim)
		require.NoError(t, r.finish(ctx, item, "", nil, errResearchPrivate))
		var saved model.Ticket
		require.NoError(t, db.First(&saved, item.ID).Error)
		require.Equal(t, next.TurboClaim, saved.TurboClaim)
	})
	for _, stage := range []string{"research", "review"} {
		t.Run(stage, func(t *testing.T) {
			deadline := time.Now().Add(time.Minute)
			item := model.Ticket{UserID: user.ID, TicketNo: "manual-" + stage, Title: "公开资料", Description: "原问题", Source: model.TicketSourceTurbo,
				RelatedKBID: &kb.ID, Status: model.TicketStatusProcessing, TurboClaim: "old-" + stage, TurboReadyAt: &deadline}
			if stage == "review" {
				item.RelatedArticleID = &article.ID
			}
			require.NoError(t, db.Create(&item).Error)
			require.NoError(t, tickets.UpdateStatus(ctx, item.ID, user.ID, request.UpdateTicketStatusRequest{Action: model.TicketActionRequestInfo, Result: "请补充"}))
			require.NoError(t, tickets.SupplementTicket(ctx, item.ID, user.ID, request.SupplementTicketRequest{Content: "仅限内部资料"}))
			var saved model.Ticket
			require.NoError(t, db.First(&saved, item.ID).Error)
			require.Equal(t, model.TicketStatusProcessing, saved.Status)
			require.Empty(t, saved.TurboClaim)
			require.Nil(t, saved.TurboReadyAt)
			require.Equal(t, reviewNeedsAttention, saved.TurboReview)
			if stage == "review" {
				require.ErrorIs(t, c.finish(ctx, item, reviewApproved, "旧结论"), errCurationLease)
			} else {
				require.NoError(t, r.finish(ctx, item, "", nil, errResearchPrivate))
			}
			next, err := c.claim(ctx)
			require.NoError(t, err)
			require.Nil(t, next)
			next, err = r.claim(ctx)
			require.NoError(t, err)
			require.Nil(t, next)
		})
	}
}

// 多个实例共用数据库。失效后下游请求应收到取消，仍持有租约的任务不受影响。
func TestProcessingClaimCancellation(t *testing.T) {
	if !strings.HasPrefix(os.Getenv("TEST_DB_NAME"), "cognik_scope_") {
		t.Skip("并发检查要求独立空库")
	}
	// 多个后台检查不能共用同一条 PostgreSQL 事务连接。
	db := dbutil.Open(t)
	ctx := t.Context()
	mode := systemconfig.NewTurboMode(db, audit.NewAuditService(audit.NewAuditRepo(db)))
	require.NoError(t, mode.Set(ctx, 0, true))
	user := model.User{Username: "cancel-test", Phone: "13900009993"}
	require.NoError(t, db.Create(&user).Error)
	deadline := time.Now().Add(time.Minute)
	item := model.Ticket{TicketNo: "cancel", UserID: user.ID, Source: model.TicketSourceTurbo, Status: model.TicketStatusProcessing, TurboClaim: "original", TurboReadyAt: &deadline}
	require.NoError(t, db.Create(&item).Error)
	old, stopOld := watchProcessingClaim(ctx, db, mode, item)
	defer stopOld()
	require.NoError(t, db.Model(&item).Update("turbo_claim", "replacement").Error)
	current, stopCurrent := watchProcessingClaim(ctx, db, mode, item)
	defer stopCurrent()
	select {
	case <-old.Done():
		require.ErrorIs(t, stopOld(), errClaimLost)
	case <-time.After(5 * time.Second):
		t.Fatal("旧任务没有及时取消")
	}
	select {
	case <-current.Done():
		t.Fatalf("有效租约误取消: %v", context.Cause(current))
	case <-time.After(2200 * time.Millisecond):
	}
	require.NoError(t, mode.Set(ctx, 0, false))
	select {
	case <-current.Done():
		require.ErrorIs(t, stopCurrent(), errClaimLost)
	case <-time.After(5 * time.Second):
		t.Fatal("关闭 Turbo 后仍未取消")
	}
	require.NoError(t, mode.Set(ctx, 0, true))
	require.NoError(t, db.Model(&item).Update("turbo_ready_at", time.Now().Add(-time.Minute)).Error)
	r := NewResearcher(db, mode, nil, nil, nil, nil, nil)
	require.NoError(t, r.finish(ctx, item, "", nil, errResearchPrivate))
	var saved model.Ticket
	require.NoError(t, db.First(&saved, item.ID).Error)
	require.Equal(t, "replacement", saved.TurboClaim)
	work, stop := watchProcessingClaim(ctx, db, mode, item)
	require.NoError(t, stop())
	require.ErrorIs(t, work.Err(), context.Canceled)
}

func TestMaintenanceClaimCancellation(t *testing.T) {
	if !strings.HasPrefix(os.Getenv("TEST_DB_NAME"), "cognik_scope_") {
		t.Skip("并发检查要求独立空库")
	}
	db := dbutil.Open(t)
	ctx := t.Context()
	mode := systemconfig.NewTurboMode(db, audit.NewAuditService(audit.NewAuditRepo(db)))
	require.NoError(t, mode.Set(ctx, 0, true))
	user := model.User{Username: "maintenance", Phone: "13900009995"}
	require.NoError(t, db.Create(&user).Error)
	kb := model.KnowledgeBase{Name: "维护", RAGWorkspaceSlug: "maintenance"}
	require.NoError(t, db.Create(&kb).Error)
	article := model.KnowledgeArticle{KBID: kb.ID, Title: "维护", Status: model.ArticleStatusPublished, ProcessStatus: "completed", ProcessingVersion: 3}
	require.NoError(t, db.Create(&article).Error)
	deadline := time.Now().Add(time.Minute)
	gap := model.TurboGap{Key: strings.Repeat("a", 64), KBID: kb.ID, UserID: user.ID, Status: statusRunning, Claim: "gap", ReadyAt: deadline}
	require.NoError(t, db.Create(&gap).Error)
	proposal, end := watchGapClaim(ctx, db, mode, gap)
	defer end()
	jobs := []context.Context{proposal}
	for _, name := range []string{"source", "publish"} {
		item := model.Ticket{TicketNo: name, UserID: user.ID, Source: model.TicketSourceTurbo, Status: model.TicketStatusResolved, TurboReview: "indexed", RelatedKBID: &kb.ID, RelatedArticleID: &article.ID, TurboArticleVersion: 3, TurboReadyAt: &deadline, TurboClaim: name}
		if name == "publish" {
			item.TurboRevisionAt = &deadline
		}
		require.NoError(t, db.Create(&item).Error)
		job, stop := watchIndexedClaim(ctx, db, mode, item, name == "publish")
		defer stop()
		jobs = append(jobs, job)
	}
	time.Sleep(2500 * time.Millisecond)
	for _, job := range jobs {
		require.NoError(t, context.Cause(job))
	}
	require.NoError(t, mode.Set(ctx, 0, false))
	for _, job := range jobs {
		select {
		case <-job.Done():
			require.ErrorIs(t, context.Cause(job), errClaimLost)
		case <-time.After(4 * time.Second):
			t.Fatal("关闭后维护任务仍在执行")
		}
	}
	require.NoError(t, mode.Set(ctx, 0, true))
	require.NoError(t, db.Model(&gap).Update("ready_at", time.Now().Add(-time.Minute)).Error)
	d := NewDiscovery(db, mode, nil, nil)
	require.NoError(t, d.finish(ctx, gap, ticketProposal{}, true))
	require.NoError(t, db.First(&gap, gap.ID).Error)
	require.Equal(t, statusRunning, gap.Status)
}

func TestGapTurnIsolation(t *testing.T) {
	if !strings.HasPrefix(os.Getenv("TEST_DB_NAME"), "cognik_scope_") {
		t.Skip("并发写入使用隔离库")
	}
	db := dbutil.Open(t)
	ctx := agent.WithTurnID(t.Context(), "turn-one")
	mode := systemconfig.NewTurboMode(db, audit.NewAuditService(audit.NewAuditRepo(db)))
	require.NoError(t, mode.Set(ctx, 0, true))
	d := NewDiscovery(db, mode, nil, nil)
	user := model.User{Username: "gap-turn", Phone: "13900009996"}
	require.NoError(t, db.Create(&user).Error)
	a := model.KnowledgeBase{Name: "一库", RAGWorkspaceSlug: "gap-first"}
	b := model.KnowledgeBase{Name: "二库", RAGWorkspaceSlug: "gap-second"}
	require.NoError(t, db.Create(&a).Error)
	require.NoError(t, db.Create(&b).Error)
	done := make(chan error, 2)
	for _, q := range []string{"如何检查 Git 版本", "Git 版本查询命令"} {
		go func() { done <- d.RecordGap(ctx, user.ID, a.ID, q) }()
	}
	for range 2 {
		require.NoError(t, <-done)
	}
	require.NoError(t, d.RecordGap(agent.WithTurnID(t.Context(), "turn-one"), user.ID, a.ID, "恢复后改写"))
	require.NoError(t, d.RecordGap(ctx, user.ID, b.ID, "另一个库"))
	require.NoError(t, d.RecordGap(agent.WithTurnID(t.Context(), "turn-two"), user.ID, a.ID, "另一个问题"))
	var gaps []model.TurboGap
	require.NoError(t, db.Where("user_id=?", user.ID).Find(&gaps).Error)
	require.Len(t, gaps, 3)
	for _, gap := range gaps {
		require.NotNil(t, gap.TurnKey)
	}
}
