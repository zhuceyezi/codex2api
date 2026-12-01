package database

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/codex2api/internal/localusage"
)

const (
	adaptiveQuotaWeek             = 7 * 24 * time.Hour
	adaptiveQuotaCycleSeed        = -2
	adaptiveResetToleranceSeconds = 5
)

func (s adaptiveQuotaState) currentCycle(now time.Time) (start, end time.Time) {
	if s.Last.Reset <= 0 {
		return time.Time{}, time.Time{}
	}
	end = time.Unix(s.Last.Reset, 0).UTC()
	for !end.After(now) {
		end = end.Add(adaptiveQuotaWeek)
	}
	return end.Add(-adaptiveQuotaWeek), end
}

// Seed once from the current window. A near-reset zero and a monotonic
// trajectory are required before using the cycle's cumulative cost.
func (db *DB) seedQuotaFromCycle(ctx context.Context, now time.Time, s *adaptiveQuotaState) (bool, error) {
	if db.GetUsageLogMode() != UsageLogModeFull || s.Anchor.At == 0 ||
		s.Last.Used < 10 || s.Last.Used >= 100 || s.Last.Reset <= now.Unix() {
		return false, nil
	}
	start, end := s.currentCycle(now)
	readings, err := db.adaptiveQuotaReadings(ctx, start.Unix()-1, s.Last.At)
	if err != nil || len(readings) == 0 {
		return false, err
	}
	first := readings[0]
	if first.at > start.Add(30*time.Minute).Unix() || first.used != 0 {
		return false, nil
	}
	var lastUsed float64
	for _, r := range readings {
		if r.plan != adaptiveQuotaPlan || r.reset < end.Unix()-adaptiveResetToleranceSeconds || r.reset > end.Unix()+adaptiveResetToleranceSeconds || r.used < lastUsed {
			return false, nil
		}
		lastUsed = r.used
	}
	var cost float64
	err = db.conn.QueryRowContext(ctx, `SELECT COALESCE(SUM(u.account_billed),0)
		FROM usage_logs u
		WHERE u.account_id=$1 AND u.channel='codex' AND u.quota_plan='prolite'
			AND u.status_code>=200 AND u.status_code<300 AND TRIM(COALESCE(u.internal_reason,''))=''
			AND u.created_at>=$2 AND u.created_at<$3
			AND EXISTS (SELECT 1 FROM codex_weekly_quota_observations q
				WHERE q.account_id=u.account_id AND q.generation=u.credential_generation AND q.plan='prolite'
				  AND q.reset_at BETWEEN $4 AND $5 AND q.observed_at>=$6 AND q.observed_at<=$7)`,
		db.adaptiveQuotaAccount, db.timeArg(start), db.timeArg(time.Unix(s.Last.At, 0)), end.Unix()-adaptiveResetToleranceSeconds, end.Unix()+adaptiveResetToleranceSeconds, start.Unix(), s.Last.At).Scan(&cost)
	if err != nil || cost <= 0 || math.IsNaN(cost) || math.IsInf(cost, 0) {
		return false, err
	}
	s.Confirmed = cost / s.Last.Used
	s.CycleSeeded = true
	s.Anchor = s.Last
	return true, nil
}

func (db *DB) adaptiveQuotaCycleModels(ctx context.Context, now time.Time, dim UsageLogFilter, group *UsageQuotaPlan) error {
	s, _, err := db.loadAdaptiveQuota(ctx)
	if err != nil {
		return err
	}
	if db.adaptiveQuotaLocal {
		firstDay := now.In(quotaHistoryLocation).AddDate(0, 0, 1-quotaCalibrationDays).Format(time.DateOnly)
		group.DailyRates = nil
		for _, point := range s.DailyRates {
			if point.Date >= firstDay {
				group.DailyRates = append(group.DailyRates, point)
			}
		}
	}
	// Show the gateway reading immediately. Only the calibration worker waits
	// for the request ledger to settle before using the reading for fitting.
	latest, err := db.adaptiveQuotaReadings(ctx, max(s.Last.At, now.Add(-adaptiveQuotaWeek).Unix()), now.Unix())
	if err != nil {
		return err
	}
	if len(latest) > 0 {
		r := latest[len(latest)-1]
		if r.plan == adaptiveQuotaPlan {
			s.Last = adaptiveQuotaReading{r.at, r.reset, r.generation, r.used}
			s.Anchor = s.Last
		}
	}
	start, end := s.currentCycle(now)
	group.Models = []UsageModelStat{}
	if start.IsZero() {
		return nil
	}
	group.CycleStart, group.CycleEnd = &start, &end
	group.Adaptive, err = db.adaptiveQuotaStatus(ctx, s, now)
	if err != nil {
		return err
	}
	through := end
	if now.Before(end) {
		through = now
	}
	where, args := db.usageSpanWhere("u.created_at", usageTimeSpan{start, through}, nil)
	where, args = usageStatsFilterWhere(where+` AND u.status_code<>499
		AND TRIM(COALESCE(u.internal_reason,''))=''`, args, UpstreamChannelCodex, dim)
	args = append(args, db.adaptiveQuotaAccount)
	quotaScope := fmt.Sprintf("(u.account_id=$%d AND u.quota_plan='prolite')", len(args))
	usageScope := quotaScope
	if localUsageQuotaPlan() == adaptiveQuotaPlan {
		localScope := fmt.Sprintf("(u.inbound_endpoint='%s' AND COALESCE(u.quota_plan,'') IN ('','prolite'))", localusage.Endpoint)
		usageScope = "(" + quotaScope + " OR " + localScope + ")"
		if db.adaptiveQuotaLocal {
			quotaScope = usageScope
		}
	}
	where += " AND " + usageScope
	fallbackParam := len(args) + 1
	args = append(args, group.USDPerPercent)
	throughReading, currentGeneration, tierSQL := "TRUE", "TRUE", "CAST('standard' AS TEXT)"
	if group.Adaptive != nil {
		args = append(args, db.timeArg(group.Adaptive.projectionAt), s.Last.Generation)
		throughReading = fmt.Sprintf("u.created_at<$%d", len(args)-1)
		currentGeneration = fmt.Sprintf("(u.credential_generation=$%d OR u.inbound_endpoint='%s')", len(args), localusage.Endpoint)
		if len(group.Adaptive.ModelRates) > 0 {
			tierSQL = sharedQuotaTierSQL
		}
	}
	rows, err := db.conn.QueryContext(ctx, fmt.Sprintf(`
		SELECT model, tier, COUNT(*), COALESCE(SUM(total_tokens),0), SUM(cost), SUM(user_cost),
		       SUM(CASE WHEN status_code>=400 THEN 1 ELSE 0 END),
		       COALESCE(SUM(CASE WHEN in_quota_pool AND status_code>=200 AND status_code<300 AND through_reading THEN
		         cost/COALESCE(NULLIF(rate,0),NULLIF(fallback_rate,0)) ELSE 0 END),0),
		       COALESCE(SUM(CASE WHEN in_quota_pool AND status_code>=200 AND status_code<300 AND NOT through_reading AND current_generation THEN cost ELSE 0 END),0)
		FROM (
			SELECT %s AS model, %s AS tier, u.total_tokens, u.status_code, COALESCE(u.account_billed,0) AS cost,
			       COALESCE(u.user_billed,0) AS user_cost, %s AS rate,
			       CAST($%d AS DOUBLE PRECISION) AS fallback_rate, %s AS through_reading, %s AS current_generation,
			       %s AS in_quota_pool
			FROM usage_logs u WHERE %s
		) cycle_usage GROUP BY 1,2`, sharedQuotaModelSQL, tierSQL, db.adaptiveQuotaRateSQL(), fallbackParam, throughReading, currentGeneration, quotaScope, where), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pastTotal, tailTotal float64
	var tails []float64
	modelIndex := make(map[string]int)
	for rows.Next() {
		var item UsageModelStat
		var tier string
		var tailCost float64
		if err := rows.Scan(&item.Model, &tier, &item.Requests, &item.Tokens, &item.AccountBilled, &item.UserBilled, &item.ErrorCount, &item.QuotaPercent, &tailCost); err != nil {
			return err
		}
		tail := 0.0
		if group.Adaptive != nil && group.Adaptive.USDPerPercent > 0 {
			rate := sharedQuotaModelRate(group.Adaptive.ModelRates, quotaModelGroup(item.Model, tier), group.Adaptive.USDPerPercent)
			tail = tailCost / rate
		}
		pastTotal += item.QuotaPercent
		tailTotal += tail
		i, exists := modelIndex[item.Model]
		if !exists {
			modelIndex[item.Model] = len(group.Models)
			tails = append(tails, tail)
			group.Models = append(group.Models, item)
			continue
		}
		combined := &group.Models[i]
		combined.Requests += item.Requests
		combined.Tokens += item.Tokens
		combined.AccountBilled += item.AccountBilled
		combined.UserBilled += item.UserBilled
		combined.ErrorCount += item.ErrorCount
		combined.QuotaPercent += item.QuotaPercent
		tails[i] += tail
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()

	if db.adaptiveQuotaLocal && dim.AccountID == nil && dim.allowsEndpoint(localusage.Endpoint) {
		requests, err := db.unpricedLocalQuotaRequests(ctx, start, through, dim, db.adaptiveQuotaRateSQL(), true)
		if err != nil {
			return err
		}
		for _, req := range requests {
			i, ok := modelIndex[req.model]
			if !ok {
				continue
			}
			if group.Adaptive != nil && group.Adaptive.USDPerPercent > 0 && !req.at.Before(group.Adaptive.projectionAt) {
				rate := sharedQuotaModelRate(group.Adaptive.ModelRates, quotaModelGroup(req.model, req.speed), group.Adaptive.USDPerPercent)
				value := req.cost / rate
				tails[i] += value
				tailTotal += value
				continue
			}
			rate := req.rate
			if rate <= 0 {
				rate = group.USDPerPercent
			}
			if rate > 0 {
				value := req.cost / rate
				group.Models[i].QuotaPercent += value
				pastTotal += value
			}
		}
	}
	// With linked local traffic, a gateway-account filter selects only part of the pool.
	if !db.adaptiveQuotaLocal {
		dim.AccountID = nil
	}
	pastScale, tailScale := 1.0, 1.0
	if group.Adaptive != nil && group.Adaptive.EstimatedUsed != nil && !dim.HasDimensionFilter() {
		observed := group.Adaptive.ObservedPercent
		if pastTotal > observed {
			pastScale = observed / pastTotal
		}
		if tailTotal > 100-observed {
			tailScale = (100 - observed) / tailTotal
		}
		total := min(100, observed+tailTotal)
		group.Adaptive.EstimatedUsed = &total
		group.UnattributedQuotaPercent = max(0, observed-pastTotal)
	}
	for i := range group.Models {
		group.Models[i].QuotaPercent = group.Models[i].QuotaPercent*pastScale + tails[i]*tailScale
	}
	return nil
}
