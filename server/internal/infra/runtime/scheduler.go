// Package runtime 提供运行时基础设施。
// Scheduler 后台调度器，当前含 TicketAutoCloseJob（每小时关闭超 7 天工单）。
package runtime

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// ticketAutoCloseService Scheduler 需要的 TicketService 方法子集（消费者定义接口）。
type ticketAutoCloseService interface {
	AutoClose(ctx context.Context, olderThan time.Time) (int64, error)
	ScanOverdueTickets(ctx context.Context, now time.Time) (int64, error)
}

// Scheduler 后台调度器。
type Scheduler struct {
	ticketSvc ticketAutoCloseService
	mu        sync.Mutex
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

// NewScheduler 创建 Scheduler 实例。
func NewScheduler(svc ticketAutoCloseService) *Scheduler {
	return &Scheduler{ticketSvc: svc}
}

// Start 启动调度器（幂等）。启动即执行一次 AutoClose 避免重启堆积，随后每小时一次。
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return
	}
	ctx, s.cancel = context.WithCancel(ctx)
	s.wg.Add(2)
	go s.run(ctx, s.doAutoClose)
	go s.run(ctx, s.doOverdueScan)
	slog.Info("后台调度器已启动")
}

// Stop 取消调度上下文，等待两个循环退出。
func (s *Scheduler) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		s.wg.Wait()
		slog.Info("后台调度器已停止")
	}
}

// run 启动后立即执行任务，随后每小时触发一次。
func (s *Scheduler) run(ctx context.Context, job func(context.Context)) {
	defer s.wg.Done()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		job(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Scheduler) doAutoClose(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	closed, err := s.ticketSvc.AutoClose(ctx, time.Now().Add(-7*24*time.Hour))
	if err != nil && parent.Err() == nil {
		slog.Error("自动关闭工单失败", "error", err)
	} else if closed > 0 {
		slog.Info("自动关闭工单完成", "count", closed)
	}
}

// RunAutoClose 手动关闭超期工单（暴露给测试使用）。
func (s *Scheduler) RunAutoClose(olderThan time.Time) (int64, error) {
	return s.ticketSvc.AutoClose(context.Background(), olderThan)
}

func (s *Scheduler) doOverdueScan(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	notified, err := s.ticketSvc.ScanOverdueTickets(ctx, time.Now())
	if err != nil && parent.Err() == nil {
		slog.Error("扫描超时工单失败", "error", err)
	} else if notified > 0 {
		slog.Info("超时工单通知已发送", "count", notified)
	}
}

// RunOverdueScan 手动扫描超时工单（暴露给测试使用）。
func (s *Scheduler) RunOverdueScan(now time.Time) (int64, error) {
	return s.ticketSvc.ScanOverdueTickets(context.Background(), now)
}
