// Package dashboard 数据看板数据访问。
package dashboard

import (
	"context"
	"sort"
	"time"

	"cognik/internal/agent/store"

	"gorm.io/gorm"
)

// DashboardRepo 看板数据访问。
type DashboardRepo struct {
	db   *gorm.DB
	chat *store.SQLiteStore
}

// WithChatStore 注入门户实际使用的对话存储，保留 PostgreSQL 中的历史统计。
func (r *DashboardRepo) WithChatStore(chat *store.SQLiteStore) *DashboardRepo {
	r.chat = chat
	return r
}

// NewDashboardRepo 创建 DashboardRepo 实例。
func NewDashboardRepo(db *gorm.DB) *DashboardRepo {
	return &DashboardRepo{db: db}
}

// TrendPoint 趋势数据点。
type TrendPoint struct {
	Date  string
	Count int64
}

func (r *DashboardRepo) CountTodayTickets(ctx context.Context) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM tickets WHERE created_at >= CURRENT_DATE AND created_at < CURRENT_DATE + INTERVAL '1 day'",
	).Scan(&count).Error
	return count, err
}

func (r *DashboardRepo) CountByStatus(ctx context.Context, status int16) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Raw("SELECT COUNT(*) FROM tickets WHERE status = ?", status).Scan(&count).Error
	return count, err
}

func (r *DashboardRepo) CountTodayChats(ctx context.Context) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM chat_sessions WHERE (created_at AT TIME ZONE 'UTC')::date = (CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date",
	).Scan(&count).Error
	if err != nil || r.chat == nil {
		return count, err
	}
	today := time.Now().UTC().Format(time.DateOnly)
	points, err := r.chat.CountQuestions(ctx, today, today, false)
	for _, point := range points {
		count += point.Count
	}
	return count, err
}

// AvgTodayConfidence 统计当前对话有检索分数的已完成回复，历史回答置信度口径不同。
func (r *DashboardRepo) AvgTodayConfidence(ctx context.Context) (*float64, error) {
	if r.chat == nil {
		return nil, nil
	}
	return r.chat.AvgRetrievalConfidence(ctx, time.Now().UTC().Format(time.DateOnly))
}

// CountFeedback 汇总当前回复和历史消息的有帮助与无帮助反馈。
func (r *DashboardRepo) CountFeedback(ctx context.Context) (helpful, unhelpful int64, err error) {
	err = r.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FILTER (WHERE feedback = ?), COUNT(*) FILTER (WHERE feedback = ?) FROM chat_messages WHERE role = ?",
		store.FeedbackHelpful, store.FeedbackUnhelpful, "assistant",
	).Row().Scan(&helpful, &unhelpful)
	if err != nil || r.chat == nil {
		return
	}
	activeHelpful, activeUnhelpful, err := r.chat.CountFeedback(ctx)
	return helpful + activeHelpful, unhelpful + activeUnhelpful, err
}

func (r *DashboardRepo) CountKnowledgeArticles(ctx context.Context) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Raw("SELECT COUNT(*) FROM knowledge_articles a JOIN knowledge_bases b ON b.id=a.kb_id WHERE b.owner_id IS NULL AND b.organization_id IS NULL").Scan(&count).Error
	return count, err
}

// GetTicketTrends 按天/周聚合工单创建趋势。
func (r *DashboardRepo) GetTicketTrends(ctx context.Context, startDate, endDate, granularity string) ([]TrendPoint, error) {
	var points []TrendPoint
	trunc := "day"
	if granularity == "week" {
		trunc = "week"
	}
	err := r.db.WithContext(ctx).Raw(
		`WITH raw AS (
  SELECT CASE WHEN ? = 'week' THEN date_trunc('week', created_at) ELSE date_trunc('day', created_at) END AS truncated
  FROM tickets
  WHERE created_at >= ?::date AND created_at < (?::date + INTERVAL '1 day')
)
SELECT TO_CHAR(truncated, 'YYYY-MM-DD') AS date, COUNT(*) AS count
FROM raw
GROUP BY truncated
ORDER BY truncated`,
		trunc, startDate, endDate,
	).Scan(&points).Error
	return points, err
}

// GetChatTrends 按天/周聚合问答趋势。
func (r *DashboardRepo) GetChatTrends(ctx context.Context, startDate, endDate string, granularity string) ([]TrendPoint, error) {
	var points []TrendPoint
	trunc := "day"
	if granularity == "week" {
		trunc = "week"
	}
	err := r.db.WithContext(ctx).Raw(
		`WITH raw AS (
  SELECT date_trunc(?, created_at AT TIME ZONE 'UTC') AS truncated
  FROM chat_sessions
  WHERE (created_at AT TIME ZONE 'UTC')::date BETWEEN ?::date AND ?::date
)
SELECT TO_CHAR(truncated, 'YYYY-MM-DD') AS date, COUNT(*) AS count
FROM raw
GROUP BY truncated
ORDER BY truncated`,
		trunc, startDate, endDate,
	).Scan(&points).Error
	if err != nil || r.chat == nil {
		return points, err
	}
	active, err := r.chat.CountQuestions(ctx, startDate, endDate, granularity == "week")
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int64, len(points)+len(active))
	for _, p := range points {
		counts[p.Date] = p.Count
	}
	for _, p := range active {
		counts[p.Date] += p.Count
	}
	points = points[:0]
	for date, count := range counts {
		points = append(points, TrendPoint{Date: date, Count: count})
	}
	sort.Slice(points, func(i, j int) bool { return points[i].Date < points[j].Date })
	return points, nil
}
