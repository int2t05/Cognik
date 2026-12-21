//go:build integration

// Package integration_test 验证调研工作进程中断或超时后的真实时钟恢复。
package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"cognik/internal/domain/system/audit"
	systemconfig "cognik/internal/domain/system/config"
	"cognik/internal/domain/ticket"
	"cognik/internal/domain/turbo"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/database"
	"cognik/internal/infra/runtime"
	"cognik/internal/shared/model"

	"github.com/stretchr/testify/require"
)

const researchExitCode = 42

// failedSearch 仅在子进程中使用。进入搜索时领取事务已提交。
type failedSearch string

func (fault failedSearch) Search(ctx context.Context, _ string, _ int) ([]adapter.WebSearchResult, error) {
	if fault == "crash" {
		os.Exit(researchExitCode)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestTurboResearchChild 只连接父进程已准备的隔离库，不迁移或清表。
func TestTurboResearchChild(t *testing.T) {
	fault := os.Getenv("COGNIK_RESEARCH_CHILD")
	if fault != "timeout" && fault != "crash" {
		t.Skip("仅用于恢复演练子进程")
	}
	require.True(t, strings.HasPrefix(apiDatabaseConfig().DBName, "cognik_recovery_"))
	db, err := database.Init(apiDatabaseConfig())
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()
	writer := audit.NewAuditService(audit.NewAuditRepo(db))
	mode := systemconfig.NewTurboMode(db, writer)
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(db), writer, runtime.NewGormTxManager(db), nil, nil, nil)
	worker := turbo.NewResearcher(db, mode, tickets, nil, failedSearch(fault), turboFetch{}, turboWorkerModel(t))
	require.NoError(t, worker.ProcessOne(t.Context()))
}

// TestAPI_TurboWorkerRecovery 不改数据库时间，等待退避或租约自然到期。
func TestAPI_TurboWorkerRecovery(t *testing.T) {
	fault := os.Getenv("COGNIK_TURBO_RECOVERY")
	if fault == "" {
		t.Skip("按需执行真实时钟恢复演练")
	}
	require.Contains(t, []string{"timeout", "crash"}, fault)
	require.True(t, strings.HasPrefix(apiDatabaseConfig().DBName, "cognik_recovery_"))
	getModel := turboWorkerModel(t)
	ts := startAPITestServerWithDiscovery(t, getModel)
	defer ts.close()
	kbID := ts.seedKB(t, "turbo-recovery")
	assertOK(t, ts.doAuth(t, http.MethodPut, "/api/v1/admin/configs/turbo", map[string]bool{"enabled": true}))
	ctx, cancel := context.WithTimeout(t.Context(), 165*time.Second)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	started := time.Now()
	require.Contains(t, askTurboIndex(t, ts), "无检索结果")
	require.NoError(t, ts.discovery.ProcessOne(ctx))
	var item model.Ticket
	require.NoError(t, ts.DB.Where("source=? AND related_kb_id=?", model.TicketSourceTurbo, kbID).Take(&item).Error)
	require.Equal(t, model.TicketStatusPending, item.Status)

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTurboResearchChild$", "-test.timeout=90s")
	cmd.Env = append(os.Environ(), "COGNIK_RESEARCH_CHILD="+fault)
	out, err := cmd.CombinedOutput()
	if fault == "crash" {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, researchExitCode, exit.ExitCode(), string(out))
	} else {
		require.NoError(t, err, string(out))
	}
	var interrupted model.Ticket
	require.NoError(t, ts.DB.First(&interrupted, item.ID).Error)
	require.Equal(t, 1, interrupted.TurboAttempts)
	require.Nil(t, interrupted.RelatedArticleID)
	require.NotNil(t, interrupted.TurboReadyAt)
	if fault == "crash" {
		require.Equal(t, model.TicketStatusProcessing, interrupted.Status)
		require.NotEmpty(t, interrupted.TurboClaim)
	} else {
		require.Equal(t, model.TicketStatusPending, interrupted.Status)
		require.Empty(t, interrupted.TurboClaim)
		require.GreaterOrEqual(t, time.Since(started), 70*time.Second)
	}
	t.Logf("fault=%s interrupted=%s", fault, time.Since(started))

	writer := audit.NewAuditService(audit.NewAuditRepo(ts.DB))
	mode := systemconfig.NewTurboMode(ts.DB, writer)
	tickets := ticket.NewTicketService(ticket.NewTicketRepo(ts.DB), writer, runtime.NewGormTxManager(ts.DB), nil, nil, nil)
	search := &turboSearch{started: make(chan struct{}), release: make(chan struct{})}
	close(search.release)
	research := turbo.NewResearcher(ts.DB, mode, tickets, ts.knowledgeSvc, search, turboFetch{}, getModel)
	curator := turbo.NewCurator(ts.DB, mode, tickets, ts.knowledgeSvc, getModel)
	turbo.ConnectWorkers(ts.discovery, research, curator)
	workers.Go(func() { research.Run(ctx) })
	workers.Go(func() { curator.Run(ctx) })
	select {
	case <-search.started:
		t.Logf("fault=%s reclaimed=%s", fault, time.Since(started))
	case <-ctx.Done():
		t.Fatal("超期未恢复领取")
	}
	var final model.Ticket
	require.Eventually(t, func() bool {
		return ts.DB.Where("id=? AND status=?", item.ID, model.TicketStatusResolved).Find(&final).RowsAffected == 1
	}, 8*time.Second, 50*time.Millisecond)
	require.Equal(t, 2, final.TurboAttempts)
	require.Equal(t, "indexed", final.TurboReview)
	require.NotNil(t, final.RelatedArticleID)
	require.Empty(t, final.TurboClaim)
	require.Nil(t, final.TurboReadyAt)
	var claims []model.TicketRecord
	require.NoError(t, ts.DB.Where("ticket_id=? AND action=?", item.ID, "turbo_claim").Order("id").Find(&claims).Error)
	require.Len(t, claims, 2)
	require.False(t, claims[1].CreatedAt.Before(*interrupted.TurboReadyAt), "提前接管")
	var article model.KnowledgeArticle
	require.NoError(t, ts.DB.First(&article, *final.RelatedArticleID).Error)
	require.Equal(t, model.ArticleStatusPublished, article.Status)
	require.Equal(t, "completed", article.ProcessStatus)
	for _, row := range []any{&model.TurboGap{}, &model.Ticket{}, &model.KnowledgeArticle{}, &model.AgentDraftReceipt{}} {
		var count int64
		require.NoError(t, ts.DB.Model(row).Count(&count).Error)
		require.EqualValues(t, 1, count, "%T", row)
	}
	var published int64
	require.NoError(t, ts.DB.Model(&model.AuditLog{}).Where("action=? AND target_id=?", "knowledge.publish", article.ID).Count(&published).Error)
	require.EqualValues(t, 1, published)
	var chunks []model.KnowledgeChunk
	require.NoError(t, ts.DB.Where("article_id=?", article.ID).Find(&chunks).Error)
	require.NotEmpty(t, chunks)
	require.Contains(t, askTurboIndex(t, ts), fmt.Sprintf("article_id=%d", article.ID))
	t.Logf("fault=%s recovered=%s chunks=%d", fault, time.Since(started), len(chunks))
}
