// 已入库工单定期核对原始来源，核验结果不直接改写已发布文章。
package turbo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"cognik/internal/domain/ticket"
	"cognik/internal/infra/adapter"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/textutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	timeSensitive = regexp.MustCompile(`(?i)最新|实时|今日|现行|当前版本|价格|费率|有效期|\b(latest|today|current version|pricing|prices?|real[- ]time)\b`)
	stableConcept = regexp.MustCompile(`(?i)基本原理|基本概念|数学定义|定理证明|历史沿革|\b(fundamentals|first principles|mathematical definition|theorem proof)\b`)
)

// 只用工单问题判断时效。稳定概念须先成功回源，才延长复查间隔。
func sourceCheckDays(item model.Ticket, state string, urgent bool) int {
	query := item.Title + " " + item.Description
	if urgent || timeSensitive.MatchString(query) {
		return 1
	}
	if state == "unchanged" && stableConcept.MatchString(query) {
		return 30
	}
	return 7
}

// RunSourceChecks 独立串行回源，避免占用待处理工单的调研线程。
func (r *Researcher) RunSourceChecks(ctx context.Context) {
	runPeriodic(ctx, "Turbo 来源复查", nil, r.CheckOneSourceSet)
}

// 已入库工单可能早于当前隐私规则。在持有工单行锁时暂停回源与修订，保留已发布版本。
func pauseLocalResearch(ctx context.Context, tx *gorm.DB, tickets *ticket.TicketService, item *model.Ticket) error {
	if err := tx.Model(item).UpdateColumns(map[string]any{
		"turbo_claim": "", "turbo_ready_at": nil, "turbo_revision_at": nil, "turbo_source_state": "restricted",
	}).Error; err != nil {
		return err
	}
	return tickets.RecordTurboAction(ctx, tx, item.ID, "turbo_needs_attention", "source_restricted", "当前检索范围仅限本地，已暂停自动回源与修订，保留现有版本，需人工核查")
}

// CheckOneSourceSet 在事务外抓取，提交前重新验证开关、租约和文章版本。
func (r *Researcher) CheckOneSourceSet(ctx context.Context) error {
	var item model.Ticket
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		enabled, err := r.mode.LockEnabled(tx)
		if err != nil || !enabled {
			return err
		}
		result := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED", Table: clause.Table{Name: "tickets"}}).
			Joins("JOIN knowledge_articles a ON a.id = tickets.related_article_id AND a.kb_id = tickets.related_kb_id AND a.processing_version = tickets.turbo_article_version").
			Where("tickets.related_kb_id IN (SELECT id FROM knowledge_bases WHERE owner_id IS NULL AND organization_id IS NULL)").
			Where("tickets.source = ? AND tickets.status = ? AND tickets.turbo_review = 'indexed' AND tickets.turbo_ready_at <= now()", model.TicketSourceTurbo, model.TicketStatusResolved).
			Where("a.status = ? AND a.process_status = 'completed'", model.ArticleStatusPublished).
			Order("tickets.turbo_ready_at, tickets.id").Limit(1).Find(&item)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		if localResearchOnly(item) {
			return pauseLocalResearch(ctx, tx, r.tickets, &item)
		}
		item.TurboClaim = uuid.NewString()
		return tx.Model(&item).UpdateColumns(map[string]any{"turbo_claim": item.TurboClaim, "turbo_revision_at": nil, "turbo_ready_at": gorm.Expr("now() + interval '4 minutes'")}).Error
	})
	if err != nil || item.ID == 0 || item.TurboClaim == "" {
		return err
	}
	work, stop := watchIndexedClaim(ctx, r.db, r.mode, item, false)
	defer stop()
	checkCtx, cancel := context.WithTimeout(adapter.WithPageScope(work, item.UserID, *item.RelatedKBID), time.Minute)
	defer cancel()
	checks, sources := r.checkSources(checkCtx, item.TurboEvidence, item.Title+" "+item.Description)
	if work.Err() != nil {
		if errors.Is(context.Cause(work), errClaimLost) {
			return nil
		}
		return context.Cause(work)
	}
	state, detail, retry := summarizeChecks(checks)
	var previous []sourceCheck
	unchanged := item.TurboSourceState == state && json.Unmarshal(item.TurboSourceChecks, &previous) == nil && slices.Equal(previous, checks)
	var revision datatypes.JSON
	var outcome string
	repair := state == "gone" && canReplaceSources(checks)
	if (state == "changed" || repair) && !retry && r.curator != nil {
		if !repair && unchanged && item.TurboRevisionResult != "" {
			revision, outcome = item.TurboRevision, item.TurboRevisionResult
		} else {
			var note string
			revision, note, err = r.prepareRevision(work, checkCtx, item, sources, checks, repair)
			if err != nil {
				retry = true
				note = "修订复核未完成，将再次核验"
			} else {
				outcome = note
			}
			detail += "；" + note
		}
	}
	if err := stop(); err != nil {
		if errors.Is(err, errClaimLost) {
			return nil
		}
		return err
	}
	raw, err := json.Marshal(checks)
	if err != nil {
		return err
	}
	var afterCommit func()
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		enabled, err := r.mode.LockEnabled(tx)
		if err != nil || !enabled {
			return err
		}
		var current model.Ticket
		match := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND turbo_claim = ? AND turbo_ready_at > now() AND status = ? AND turbo_review = 'indexed' AND related_article_id = ? AND turbo_article_version = ?", item.ID, item.TurboClaim, model.TicketStatusResolved, *item.RelatedArticleID, item.TurboArticleVersion).
			Limit(1).Find(&current)
		if match.Error != nil || match.RowsAffected == 0 {
			return match.Error
		}
		// 同一版本全部来源连续两轮明确撤回，且已跨过一天的复核窗口。
		allGone := state == "gone" && !slices.ContainsFunc(checks, func(c sourceCheck) bool {
			return c.State != "gone" && (c.State != "notice" || c.AddressChanged)
		})
		withdraw := false
		if allGone && unchanged && current.TurboSourceCheckedAt != nil {
			if err := tx.Raw("SELECT now() >= ?::timestamptz + interval '24 hours'", *current.TurboSourceCheckedAt).Scan(&withdraw).Error; err != nil {
				return err
			}
		}
		var article model.KnowledgeArticle
		query := tx.Select("id").Clauses(clause.Locking{Strength: "SHARE"})
		if withdraw {
			query = tx.Clauses(clause.Locking{Strength: "UPDATE"})
		} else if state == "gone" && (!unchanged || outcome != item.TurboRevisionResult) {
			query = query.Select("id", "content")
		}
		valid := query.
			Where("id = ? AND kb_id = ? AND processing_version = ? AND status = ? AND process_status = 'completed'", *item.RelatedArticleID, *item.RelatedKBID, item.TurboArticleVersion, model.ArticleStatusPublished).Limit(1).Find(&article)
		if valid.Error != nil {
			return valid.Error
		}
		if valid.RowsAffected == 0 {
			return tx.Model(&current).UpdateColumns(map[string]any{"turbo_claim": "", "turbo_ready_at": nil, "turbo_revision": nil, "turbo_revision_result": ""}).Error
		}
		urgent := retry || allGone || (!unchanged && (state == "changed" || state == "gone"))
		var next any = gorm.Expr("now() + ? * interval '1 day'", sourceCheckDays(current, state, urgent))
		if withdraw {
			afterCommit, err = r.knowledge.DisableWithdrawn(ctx, tx, &article)
			if err != nil {
				return err
			}
			next = nil
			state = "withdrawn"
			detail = "全部来源间隔至少 24 小时连续两次明确撤回，已停用文章，等待人工复核；" + detail
		}
		var revisionAt any
		if len(revision) > 0 {
			revisionAt = gorm.Expr("now()")
		}
		if err := tx.Model(&current).UpdateColumns(map[string]any{
			"turbo_revision_at": revisionAt, "turbo_review_attempts": 0,
			"turbo_claim": "", "turbo_ready_at": next,
			"turbo_revision_result": outcome,
			"turbo_revision":        revision,
			"turbo_source_checks":   datatypes.JSON(raw),
			"turbo_source_state":    state, "turbo_source_checked_at": gorm.Expr("now()"),
		}).Error; err != nil {
			return err
		}
		if !withdraw && unchanged && outcome == item.TurboRevisionResult {
			return nil
		}
		if state == "gone" {
			detail += fmt.Sprintf("；文章版本 %d，%s", item.TurboArticleVersion, withdrawalImpact(article.Content, current.TurboEvidence, checks))
		}
		return r.tickets.RecordTurboAction(ctx, tx, item.ID, "turbo_source_"+state, "source_"+state, detail)
	})
	if err == nil && afterCommit != nil {
		afterCommit()
	}
	return err
}

// sourceRevision 只保存通过独立复核的候选正文，不改变门户当前可见的版本。
type sourceRevision struct {
	ArticleID      int64            `json:"article_id"`
	ArticleVersion int64            `json:"article_version"`
	Content        string           `json:"content"`
	Sources        []ResearchSource `json:"sources"`
}

// 对照本轮原文重新复核。来源跳转或转载合并会改变证据独立性，不能沿用原编号。
func (r *Researcher) prepareRevision(ctx, checkCtx context.Context, item model.Ticket, sources []ResearchSource, checks []sourceCheck, repair bool) (datatypes.JSON, string, error) {
	seen := make(map[string]bool)
	for i, check := range checks {
		if repair && (check.State == "gone" || check.State == "notice") {
			continue
		}
		if textutil.HasPrivateHint(sources[i].Body) || textutil.HasPrivateHint(sources[i].TableHeader) {
			return nil, "来源含有不宜外发的信息，需人工核查", nil
		}
		if check.AddressChanged || seen[check.Digest] {
			return nil, "来源地址变化或正文重复，需重新选源", nil
		}
		seen[check.Digest] = true
	}
	var article model.KnowledgeArticle
	err := r.db.WithContext(ctx).Select("content").Where("id = ? AND kb_id = ? AND processing_version = ? AND status = ? AND process_status = 'completed'", *item.RelatedArticleID, *item.RelatedKBID, item.TurboArticleVersion, model.ArticleStatusPublished).First(&article).Error
	if err != nil {
		return nil, "", err
	}
	content := strings.TrimSpace(strings.ReplaceAll(article.Content, "\r\n", "\n"))
	reviewContent := content
	if repair {
		var note string
		reviewContent, note, err = r.replaceSources(checkCtx, item, content, sources, checks)
		if note != "" || err != nil {
			return nil, note, err
		}
	}
	raw, err := json.Marshal(sources)
	if err != nil {
		return nil, "", err
	}
	reviewCtx, cancel := context.WithTimeout(ctx, 155*time.Second)
	defer cancel()
	result, err := r.curator.verify(reviewCtx, item.Description, reviewContent, raw)
	if err != nil {
		return nil, "", err
	}
	if result.rejection != "" {
		return nil, "修订未通过：" + result.rejection, nil
	}
	if result.content == content {
		return nil, "现有正文通过复核，无需改写", nil
	}
	candidate := sourceRevision{ArticleID: *item.RelatedArticleID, ArticleVersion: item.TurboArticleVersion, Content: result.content, Sources: sources}
	data, err := json.Marshal(candidate)
	return data, "修订候选稿已通过逐项引文复核，尚未发布", err
}

// 顺序与原始证据一致，保留最近一次观察，不覆盖入库时的核验基线。
type sourceCheck struct {
	State          string `json:"state"`
	Digest         string `json:"page_sha256,omitempty"`
	AddressChanged bool   `json:"address_changed,omitempty"`
	ExcerptMissing bool   `json:"excerpt_missing,omitempty"`
}

func (r *Researcher) checkSources(ctx context.Context, evidence []byte, query string) ([]sourceCheck, []ResearchSource) {
	var sources []ResearchSource
	if json.Unmarshal(evidence, &sources) != nil || len(sources) == 0 {
		return nil, nil
	}
	checks := make([]sourceCheck, len(sources))
	for i, source := range sources {
		check := &checks[i]
		check.State = "unavailable"
		v := source.Version
		if v == nil || v.PageSHA256 == "" || ctx.Err() != nil {
			continue
		}
		if _, _, ok := sourceIdentity(v.RequestedURL); !ok {
			continue
		}
		body, meta, err := r.fetch.Fetch(ctx, v.RequestedURL)
		if errors.Is(err, adapter.PageStatusError(http.StatusGone)) {
			check.State = "gone"
			continue
		}
		if err != nil {
			continue
		}
		final := meta.FinalURL
		if final == "" {
			final = v.RequestedURL
		}
		url, _, ok := sourceIdentity(final)
		if !ok {
			continue
		}
		check.AddressChanged = url != source.URL
		if hasWithdrawalNotice(meta.Title, body) {
			check.State = "notice"
			check.Digest = pageDigest(meta.Title + "\n" + body)
			continue
		}
		if strings.TrimSpace(body) == "" {
			continue
		}
		check.Digest = pageDigest(body)
		check.State = "unchanged"
		if check.AddressChanged || check.Digest != v.PageSHA256 {
			check.State = "changed"
			// 原选段仍存在时也可能新增例外条款，不能直接视为原结论有效。
			canonical := normalizeEvidenceText(body)
			check.ExcerptMissing = !strings.Contains(canonical, normalizeEvidenceText(source.Body)) ||
				!strings.Contains(canonical, normalizeEvidenceText(source.TableHeader))
			sources[i] = extractSource(v.RequestedURL, url, body, query, source.Body, meta)
		}
	}
	return checks, sources
}

// 汇总优先级仅用于工单展示，任一来源暂不可用都需要提前重试。
func summarizeChecks(checks []sourceCheck) (string, string, bool) {
	if len(checks) == 0 {
		return "unavailable", "缺少可复查的来源基线", true
	}
	state, retry := "unchanged", false
	var details []string
	for i, check := range checks {
		var note string
		switch check.State {
		case "gone":
			state, note = "gone", "返回 HTTP 410，需核查是否撤回"
		case "notice":
			state, note = "gone", "页面明确声明撤回，需核查"
			if check.AddressChanged {
				note = "跳转后的页面声明撤回，需人工核查原地址"
			}
		case "changed":
			if state != "gone" {
				state = "changed"
			}
			note = "正文变化"
			if check.AddressChanged {
				note = "最终地址变化"
			}
			if check.ExcerptMissing {
				note += "，原选段或表头已缺失"
			} else {
				note += "，原选段仍在"
			}
		case "unavailable":
			if state == "unchanged" {
				state = "unavailable"
			}
			retry, note = true, "暂不可用，将再次核验"
		default:
			continue
		}
		details = append(details, fmt.Sprintf("来源 [%d] %s", i+1, note))
	}
	if len(details) == 0 {
		return state, "来源正文与入库时一致", false
	}
	return state, strings.Join(details, "；"), retry
}
