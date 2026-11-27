package database

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"time"

	"github.com/codex2api/internal/localusage"
)

func recordLocalQuotaSample(ctx context.Context, tx *sql.Tx, q localusage.QuotaSample) (bool, error) {
	complete := 0
	if q.CaptureComplete {
		complete = 1
	}
	r, err := tx.ExecContext(ctx, `INSERT INTO codex_local_quota_samples
  (pool_id,plan,observed_at,reset_at,used_percent,capture_complete)
  VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(pool_id,observed_at) DO NOTHING`,
		q.PoolID, q.PlanType, q.ObservedAt.UnixMilli(), q.ResetsAt, *q.UsedPercent, complete)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

type localQuotaLedgerEntry struct {
	id, at int64
	cost   float64
}

func independentReferenceCost(ledger []localQuotaLedgerEntry, start, end int64) (float64, []localQuotaLedgerEntry) {
	lo := sort.Search(len(ledger), func(i int) bool { return ledger[i].at > start })
	hi := sort.Search(len(ledger), func(i int) bool { return ledger[i].at > end })
	matched := ledger[lo:hi]
	if len(matched) == 0 {
		return 0, nil
	}
	last, cost := start, 0.0
	for _, request := range matched {
		if request.cost <= 0 || request.at-last > quotaMaxIdleGap.Milliseconds() {
			return 0, nil
		}
		cost += request.cost
		last = request.at
	}
	if end-last > quotaMaxIdleGap.Milliseconds() || math.IsInf(cost, 0) || math.IsNaN(cost) {
		return 0, nil
	}
	return cost, matched
}

// Use only independently observed, explicitly fully covered intervals. Never
// infer on a reset, a numeric plateau, a missing-priced request, or gaps.
func fitIndependentLocalQuota(obs []localQuotaObservation, ledger map[string][]localQuotaLedgerEntry) (map[localQuotaKey]UsageQuotaPlan, map[int64]localQuotaKey) {
	samples := make(map[localQuotaKey][]quotaSample)
	latest := make(map[localQuotaKey]localQuotaObservation)
	matches := make(map[int64]localQuotaKey)
	var anchor, previous localQuotaObservation
	hasAnchor := false
	for _, n := range obs {
		latest[n.key] = n
		if !n.eligible {
			hasAnchor = false
			continue
		}
		if !hasAnchor || n.key != previous.key || n.reset != previous.reset || n.used < previous.used ||
			n.at <= previous.at || n.at-previous.at > quotaMaxIdleGap.Milliseconds() ||
			n.at-anchor.at > quotaMaxSampleSpan.Milliseconds() {
			anchor, previous, hasAnchor = n, n, true
			continue
		}
		previous = n
		delta := n.used - anchor.used
		if delta < 1 {
			continue
		}
		if n.used < 100 {
			cost, used := independentReferenceCost(ledger[n.key.pool], anchor.at, n.at)
			if cost > 0 {
				samples[n.key] = append(samples[n.key], quotaSample{dollarsPerPoint: cost / delta, points: delta})
				for _, e := range used {
					matches[e.id] = n.key
				}
			}
		}
		anchor = n
	}
	result := make(map[localQuotaKey]UsageQuotaPlan, len(latest))
	for key, o := range latest {
		plan := fitQuotaPlan(key.plan, samples[key])
		at, reset := time.UnixMilli(o.at).UTC(), time.Unix(o.reset, 0).UTC()
		plan.Source, plan.PoolID, plan.RateBasis = localusage.Endpoint, key.pool, localQuotaRateBasis
		plan.ObservedUsedPercent, plan.ObservedAt, plan.ObservedResetsAt = &o.used, &at, &reset
		result[key] = plan
	}
	return result, matches
}

func (db *DB) getIndependentLocalQuotaStats(ctx context.Context, start, end time.Time, dim UsageLogFilter, now time.Time) ([]UsageQuotaPlan, error) {
	// Keep a settling period so background-report ingestion can catch up with
	// the distinct official gauge trajectory.
	since, until := now.AddDate(0, 0, -quotaCalibrationDays).UnixMilli(), now.Add(-30*time.Second).UnixMilli()
	rows, err := db.conn.QueryContext(ctx, `SELECT pool_id,plan,observed_at,reset_at,used_percent,capture_complete
  FROM codex_local_quota_samples WHERE observed_at >= $1 AND observed_at < $2
  ORDER BY pool_id,observed_at`, since, now.Add(10*time.Minute).UnixMilli())
	if err != nil {
		return nil, err
	}
	var obs []localQuotaObservation
	for rows.Next() {
		var o localQuotaObservation
		var eligible int
		if err = rows.Scan(&o.key.pool, &o.key.plan, &o.at, &o.reset, &o.used, &eligible); err != nil {
			rows.Close()
			return nil, err
		}
		o.eligible = eligible == 1 && o.at < until
		obs = append(obs, o)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(obs) == 0 {
		return nil, nil
	}
	// No need to scan the request ledger when no pool claims complete coverage.
	hasEligible := false
	for _, o := range obs {
		hasEligible = hasEligible || o.eligible
	}
	ledger := make(map[string][]localQuotaLedgerEntry)
	if hasEligible {
		rows, err = db.conn.QueryContext(ctx, `SELECT b.pool_id,b.usage_log_id,b.occurred_at,b.reference_cost
    FROM codex_local_event_bindings b JOIN usage_logs u ON u.id=b.usage_log_id WHERE
    b.pool_id<>'' AND b.occurred_at >= $1 AND b.occurred_at < $2
    ORDER BY b.pool_id,b.occurred_at,b.usage_log_id`, since, until)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pool string
			var e localQuotaLedgerEntry
			if err = rows.Scan(&pool, &e.id, &e.at, &e.cost); err != nil {
				rows.Close()
				return nil, err
			}
			ledger[pool] = append(ledger[pool], e)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	plans, matches := fitIndependentLocalQuota(obs, ledger)
	hasRate := false
	for _, g := range plans {
		hasRate = hasRate || g.USDPerPercent > 0
	}
	if hasRate && len(matches) > 0 {
		where, args := db.usageSpanWhere("u.created_at", usageTimeSpan{start, end}, nil)
		where, args = usageStatsFilterWhere(where, args, UpstreamChannelCodex, dim)
		rows, err = db.conn.QueryContext(ctx, `SELECT b.usage_log_id,u.model,b.reference_cost,u.total_tokens
    FROM codex_local_event_bindings b JOIN usage_logs u ON u.id=b.usage_log_id WHERE
    b.pool_id<>'' AND `+where, args...)
		if err != nil {
			return nil, err
		}
		type modelMap map[string]UsageModelStat
		byGroup := make(map[localQuotaKey]modelMap)
		for rows.Next() {
			var id, tokens int64
			var model string
			var cost float64
			if err = rows.Scan(&id, &model, &cost, &tokens); err != nil {
				rows.Close()
				return nil, err
			}
			key, ok := matches[id]
			if !ok || plans[key].USDPerPercent <= 0 {
				continue
			}
			items := byGroup[key]
			if items == nil {
				items = make(modelMap)
				byGroup[key] = items
			}
			m := items[model]
			m.Model = model
			m.Requests++
			m.Tokens += tokens
			m.QuotaPercent += cost / plans[key].USDPerPercent
			items[model] = m
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return nil, err
		}
		for key, items := range byGroup {
			p := plans[key]
			for _, m := range items {
				p.Models = append(p.Models, m)
			}
			sort.Slice(p.Models, func(i, j int) bool {
				if p.Models[i].QuotaPercent != p.Models[j].QuotaPercent {
					return p.Models[i].QuotaPercent > p.Models[j].QuotaPercent
				}
				return p.Models[i].Model < p.Models[j].Model
			})
			plans[key] = p
		}
	}
	out := make([]UsageQuotaPlan, 0, len(plans))
	for _, p := range plans {
		out = append(out, p)
	}
	return mergeLocalQuotaPlans(nil, out), nil
}

// A pool using independent measurements must not silently blend them with
// legacy per-request observations. Independent data wins for that pool/plan.
func mergeLocalQuotaPlans(paired, independent []UsageQuotaPlan) []UsageQuotaPlan {
	byKey := make(map[localQuotaKey]UsageQuotaPlan)
	for _, p := range paired {
		byKey[localQuotaKey{p.PoolID, p.Plan}] = p
	}
	for _, p := range independent {
		byKey[localQuotaKey{p.PoolID, p.Plan}] = p
	}
	out := make([]UsageQuotaPlan, 0, len(byKey))
	for _, p := range byKey {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Plan != out[j].Plan {
			return out[i].Plan < out[j].Plan
		}
		return out[i].PoolID < out[j].PoolID
	})
	return out
}
