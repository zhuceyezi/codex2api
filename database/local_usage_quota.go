package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/codex2api/internal/localusage"
)

const localQuotaRateBasis = "standard-reference"

// LocalQuotaReference exposes the ledger weight used for calibration.
type LocalQuotaReference struct {
	PoolID string  `json:"pool_id"`
	Plan   string  `json:"plan,omitempty"`
	USD    float64 `json:"usd"`
}

func (db *DB) ensureLocalWeeklyQuotaSchema(ctx context.Context) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS codex_local_weekly_quota (
            usage_log_id BIGINT PRIMARY KEY REFERENCES usage_logs(id) ON DELETE CASCADE,
            pool_id TEXT NOT NULL, plan TEXT NOT NULL,
            observed_at BIGINT NOT NULL, reset_at BIGINT NOT NULL,
            used_percent DOUBLE PRECISION NOT NULL, reference_cost DOUBLE PRECISION NOT NULL, fit_eligible INTEGER NOT NULL DEFAULT 0
        )`,
		`CREATE INDEX IF NOT EXISTS codex_local_weekly_quota_by_time ON codex_local_weekly_quota(observed_at)`,
		`CREATE TABLE IF NOT EXISTS codex_local_event_bindings (
            event_id TEXT PRIMARY KEY,
            usage_log_id BIGINT UNIQUE NOT NULL REFERENCES usage_logs(id) ON DELETE CASCADE,
            exact_fingerprint TEXT NOT NULL,
            pool_id TEXT NOT NULL,
            occurred_at BIGINT NOT NULL,
            reference_cost DOUBLE PRECISION NOT NULL
        )`,
		`CREATE INDEX IF NOT EXISTS codex_local_event_bindings_pool_time ON codex_local_event_bindings(pool_id,occurred_at)`,
		`CREATE TABLE IF NOT EXISTS codex_local_quota_samples (
            pool_id TEXT NOT NULL, plan TEXT NOT NULL,
            observed_at BIGINT NOT NULL, reset_at BIGINT NOT NULL,
            used_percent DOUBLE PRECISION NOT NULL, capture_complete INTEGER NOT NULL DEFAULT 0,
            PRIMARY KEY (pool_id,observed_at)
        )`,
		`CREATE INDEX IF NOT EXISTS codex_local_quota_samples_by_time ON codex_local_quota_samples(observed_at)`,
	} {
		if _, err := db.conn.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// Use the known canonical standard-rate card solely as weights for the fit.
// Never mark these weights as account/user charges, apply a guessed speed
// multiplier, or use the unknown-model fallback.
func localQuotaReferenceCost(e localusage.Event) float64 {
	if e.Tokens.CacheWrite != nil && *e.Tokens.CacheWrite > 0 {
		return 0
	}
	key := CanonicalBillingModelKey(e.Model)
	for _, r := range modelPricingRules {
		if key != r.model {
			continue
		}
		p := r.pricing
		t := e.Tokens
		cacheRate := p.CacheReadPricePerMToken
		if cacheRate <= 0 {
			cacheRate = p.InputPricePerMToken
		}
		return (float64(t.Input-t.Cached)*p.InputPricePerMToken +
			float64(t.Cached)*cacheRate + float64(t.Output)*p.OutputPricePerMToken) / 1e6
	}
	return 0
}

// Only immutable original usage facts participate. Exact event timestamp is
// included even on engines which store the main log timestamp to the second.
func localUsageFingerprint(e localusage.Event) string {
	b, _ := json.Marshal(struct {
		ID, Model string
		Timestamp string
		Tokens    localusage.Tokens
	}{e.ID, e.Model, e.CreatedAt.UTC().Format(time.RFC3339Nano), e.Tokens})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func bindLocalUsageEvent(ctx context.Context, tx *sql.Tx, id int64, e localusage.Event) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO codex_local_event_bindings
        (event_id,usage_log_id,exact_fingerprint,pool_id,occurred_at,reference_cost)
        VALUES($1,$2,$3,$4,$5,$6)`, e.ID, id, localUsageFingerprint(e), e.ValidQuotaPool(), e.CreatedAt.UnixMilli(), localQuotaReferenceCost(e))
	return err
}

func enrichLocalWeeklyQuota(ctx context.Context, tx *sql.Tx, e localusage.Event) (bool, error) {
	if e.WeeklyQuota == nil || e.ValidQuotaPool() == "" || e.WeeklyQuota.PoolID != e.ValidQuotaPool() ||
		!e.WeeklyQuota.Valid(e.CreatedAt) {
		return false, nil
	}
	var id int64
	var fingerprint, pool string
	err := tx.QueryRowContext(ctx, `SELECT b.usage_log_id,b.exact_fingerprint,b.pool_id
        FROM codex_local_event_bindings b JOIN usage_logs u ON u.id=b.usage_log_id WHERE b.event_id=$1`, e.ID).Scan(&id, &fingerprint, &pool)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} // legacy report or deleted log
	if err != nil {
		return false, err
	}
	if fingerprint != localUsageFingerprint(e) || pool != e.ValidQuotaPool() {
		return false, nil
	}
	return recordLocalWeeklyQuota(ctx, tx, id, e)
}

func recordLocalWeeklyQuota(ctx context.Context, tx *sql.Tx, id int64, e localusage.Event) (bool, error) {
	q := e.WeeklyQuota
	if q == nil || !q.Valid(e.CreatedAt) || q.PoolID != e.ValidQuotaPool() {
		return false, nil
	}
	eligible := 0
	if q.CalibrationEligible {
		eligible = 1
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO codex_local_weekly_quota
        (usage_log_id,pool_id,plan,observed_at,reset_at,used_percent,reference_cost,fit_eligible)
        VALUES($1,$2,$3,$4,$5,$6,$7,$8)
        ON CONFLICT (usage_log_id) DO NOTHING`, id, q.PoolID, q.PlanType, q.ObservedAt.UnixMilli(), q.ResetsAt, *q.UsedPercent, localQuotaReferenceCost(e), eligible)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

type localQuotaKey struct{ pool, plan string }
type localQuotaObservation struct {
	key        localQuotaKey
	at, reset  int64
	used, cost float64
	eligible   bool
}

// Samples are limited to the same opaque pool and observed reset cycle. A
// decreasing reading, unknown cost, or too much time between local records
// must not create a denominator. Duplicate percentages are retained as
// observations for covering rounding before the next increase.
func fitLocalWeeklyQuota(obs []localQuotaObservation) map[localQuotaKey]UsageQuotaPlan {
	samples := make(map[localQuotaKey][]quotaSample)
	latest := make(map[localQuotaKey]localQuotaObservation)
	var anchor, previous localQuotaObservation
	var hasAnchor bool
	var cost float64
	complete := true
	for _, n := range obs {
		if n.key.plan != "" {
			prev, ok := latest[n.key]
			if !ok || n.at > prev.at {
				latest[n.key] = n
			}
			if _, ok := samples[n.key]; !ok {
				samples[n.key] = nil
			}
		}
		if n.key.plan == "" || !n.eligible {
			// A known pool request without its own trustworthy snapshot
			// breaks the observed interval. Never treat it as free use.
			hasAnchor = false
			continue
		}
		if !hasAnchor || n.key != previous.key || n.reset != previous.reset || n.used < previous.used ||
			n.at <= previous.at || n.at-previous.at > quotaMaxIdleGap.Milliseconds() ||
			n.at-anchor.at > quotaMaxSampleSpan.Milliseconds() {
			anchor, previous, cost, complete, hasAnchor = n, n, 0, true, true
			continue
		}
		previous = n
		cost += n.cost
		if n.cost <= 0 {
			complete = false
		}
		delta := n.used - anchor.used
		if delta < 1 {
			continue
		}
		if complete && n.used < 100 && cost > 0 && !math.IsNaN(cost) && !math.IsInf(cost, 0) {
			samples[n.key] = append(samples[n.key], quotaSample{dollarsPerPoint: cost / delta, points: delta})
		}
		anchor, cost, complete = n, 0, true
	}
	out := make(map[localQuotaKey]UsageQuotaPlan, len(samples))
	for key, s := range samples {
		plan := fitQuotaPlan(key.plan, s)
		plan.Source, plan.PoolID, plan.RateBasis = localusage.Endpoint, key.pool, localQuotaRateBasis
		reading := latest[key]
		at, reset := time.UnixMilli(reading.at).UTC(), time.Unix(reading.reset, 0).UTC()
		plan.ObservedUsedPercent, plan.ObservedAt, plan.ObservedResetsAt = &reading.used, &at, &reset
		out[key] = plan
	}
	return out
}

func (db *DB) getLocalWeeklyQuotaModelStats(ctx context.Context, start, end time.Time, dim UsageLogFilter, now time.Time) ([]UsageQuotaPlan, error) {
	if dim.AccountID != nil || dim.APIKeyID != nil || !dim.allowsEndpoint(localusage.Endpoint) {
		return nil, nil
	}
	rows, err := db.conn.QueryContext(ctx, `SELECT b.pool_id,COALESCE(q.plan,''),COALESCE(q.observed_at,b.occurred_at),
        COALESCE(q.reset_at,0),COALESCE(q.used_percent,0),COALESCE(q.reference_cost,0),COALESCE(q.fit_eligible,0)
        FROM codex_local_event_bindings b JOIN usage_logs u ON u.id=b.usage_log_id
        LEFT JOIN codex_local_weekly_quota q ON q.usage_log_id=b.usage_log_id
        WHERE b.pool_id<>'' AND b.occurred_at >= $1 AND b.occurred_at < $2
        ORDER BY b.pool_id,b.occurred_at,b.usage_log_id`, now.AddDate(0, 0, -quotaCalibrationDays).UnixMilli(), now.Add(-30*time.Second).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var observations []localQuotaObservation
	for rows.Next() {
		var x localQuotaObservation
		var eligible int
		if err := rows.Scan(&x.key.pool, &x.key.plan, &x.at, &x.reset, &x.used, &x.cost, &eligible); err != nil {
			return nil, err
		}
		x.eligible = eligible == 1
		observations = append(observations, x)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	plans := fitLocalWeeklyQuota(observations)
	if len(plans) == 0 {
		return db.getIndependentLocalQuotaStats(ctx, start, end, dim, now)
	}
	where, args := db.usageSpanWhere("u.created_at", usageTimeSpan{start, end}, nil)
	where, args = usageStatsFilterWhere(where, args, UpstreamChannelCodex, dim)
	rows, err = db.conn.QueryContext(ctx, `SELECT q.pool_id,q.plan,u.model,SUM(q.reference_cost),COUNT(*),SUM(u.total_tokens)
      FROM codex_local_weekly_quota q JOIN usage_logs u ON u.id=q.usage_log_id
      WHERE q.reference_cost>0 AND q.fit_eligible=1 AND `+where+` GROUP BY 1,2,3`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key localQuotaKey
		var item UsageModelStat
		var cost float64
		if err := rows.Scan(&key.pool, &key.plan, &item.Model, &cost, &item.Requests, &item.Tokens); err != nil {
			return nil, err
		}
		plan, ok := plans[key]
		if !ok || plan.USDPerPercent <= 0 {
			continue
		}
		item.QuotaPercent = cost / plan.USDPerPercent
		plan.Models = append(plan.Models, item)
		plans[key] = plan
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]UsageQuotaPlan, 0, len(plans))
	for _, p := range plans {
		sort.Slice(p.Models, func(i, j int) bool {
			if p.Models[i].QuotaPercent != p.Models[j].QuotaPercent {
				return p.Models[i].QuotaPercent > p.Models[j].QuotaPercent
			}
			return p.Models[i].Model < p.Models[j].Model
		})
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Plan != out[j].Plan {
			return out[i].Plan < out[j].Plan
		}
		return out[i].PoolID < out[j].PoolID
	})
	independent, err := db.getIndependentLocalQuotaStats(ctx, start, end, dim, now)
	if err != nil {
		return nil, err
	}
	return mergeLocalQuotaPlans(out, independent), nil
}
