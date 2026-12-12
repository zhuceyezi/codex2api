package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/codex2api/internal/localusage"
)

func (db *DB) ensureLocalUsageRequestMetadataSchema(ctx context.Context) error {
	_, err := db.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS codex_local_request_metadata (
       usage_log_id BIGINT PRIMARY KEY REFERENCES usage_logs(id) ON DELETE CASCADE,
       metadata TEXT NOT NULL,
       cache_write_input_tokens BIGINT
    )`)
	return err
}

func recordLocalUsageRequestMetadata(ctx context.Context, tx *sql.Tx, id int64, m *localusage.RequestMetadata, writes *int64) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO codex_local_request_metadata(usage_log_id, metadata, cache_write_input_tokens) VALUES($1,$2,$3)`, id, string(data), writes)
	return err
}

func parseLocalRequestMetadata(raw string) *localusage.RequestMetadata {
	if raw == "" {
		return nil
	}
	var data localusage.RequestMetadata
	if json.Unmarshal([]byte(raw), &data) != nil {
		return nil
	}
	return data.Sanitized()
}

// LocalAPIReference is the gateway-equivalent price calculated from the reported request.
type LocalAPIReference struct {
	USD                         float64 `json:"usd"`
	Speed                       string  `json:"speed"`
	InputCost                   float64 `json:"input_cost"`
	OutputCost                  float64 `json:"output_cost"`
	CacheReadCost               float64 `json:"cache_read_cost"`
	InputPrice                  float64 `json:"input_price_per_mtoken"`
	OutputPrice                 float64 `json:"output_price_per_mtoken"`
	CacheReadPrice              float64 `json:"cache_read_price_per_mtoken"`
	LongContext                 bool    `json:"long_context,omitempty"`
	LongContextThreshold        int     `json:"long_context_threshold,omitempty"`
	CacheWriteSurchargeExcluded bool    `json:"cache_write_surcharge_excluded,omitempty"`
}

func (l *UsageLog) populateLocalAPIReference() {
	if l.InboundEndpoint != localusage.Endpoint || l.InputTokens < 0 || l.OutputTokens < 0 ||
		l.CachedTokens < 0 || l.CachedTokens > l.InputTokens ||
		(l.InputTokens == 0 && l.OutputTokens == 0) {
		return
	}
	// Unlike normal gateway billing, a local quote may not use fallback prices
	// for models that do not have an identifiable rate card.
	key := CanonicalBillingModelKey(l.Model)
	known := false
	for _, rule := range modelPricingRules {
		if rule.model == key {
			known = true
			break
		}
	}
	if !known {
		return
	}
	speed := "standard"
	if m := l.LocalRequestMetadata; m != nil && (m.Speed == "fast" ||
		(m.Speed == "ultrafast" && GetModelPricing(l.Model).UltrafastMultiplier > 0)) {
		speed = m.Speed
	}
	// The reporter doesn't know cache-write retention. Price those inputs at
	// the regular input rate and make clear that no write premium is included.
	breakdown := CalculateCostBreakdownWithCacheWritesAt(l.InputTokens, l.OutputTokens, l.CachedTokens, 0, 0, l.Model, speed, l.CreatedAt)
	if breakdown.TotalCost <= 0 || math.IsNaN(breakdown.TotalCost) || math.IsInf(breakdown.TotalCost, 0) {
		return
	}
	l.LocalAPIReference = &LocalAPIReference{
		USD: breakdown.TotalCost, Speed: speed, LongContext: breakdown.LongContext, LongContextThreshold: breakdown.LongContextThreshold,
		InputCost: breakdown.InputCost, OutputCost: breakdown.OutputCost, CacheReadCost: breakdown.CacheReadCost,
		InputPrice: breakdown.InputPricePerMToken, OutputPrice: breakdown.OutputPricePerMToken, CacheReadPrice: breakdown.CacheReadPricePerMToken,
		CacheWriteSurchargeExcluded: l.CacheWriteInputTokens == nil || *l.CacheWriteInputTokens > 0,
	}
}

func localUsageQuotaPlan() string {
	return strings.ToLower(strings.TrimSpace(os.Getenv("CODEX_LOCAL_USAGE_QUOTA_PLAN")))
}

// A new model can start on fallback prices before its own card is synced.
// Use a consistent API reference for local quota estimates without changing
// the historical account or user charges.
func discoveredQuotaPrices() map[string]ModelPricingOverride {
	prices := make(map[string]ModelPricingOverride)
	for key, price := range currentModelPricingOverrides() {
		if price.Input > 0 && price.Output > 0 && discoveredGPTPricingKey(key) == key {
			prices[key] = price
		}
	}
	return prices
}

type localQuotaAdjustment struct {
	model      string
	speed      string
	tokens     int64
	at         time.Time
	cost, rate float64
}

func (db *DB) localQuotaAdjustments(ctx context.Context, start, end time.Time, dim UsageLogFilter, rateSQL string, shared bool) ([]localQuotaAdjustment, error) {
	where, args := db.usageSpanWhere("u.created_at", usageTimeSpan{start, end}, nil)
	where, args = usageStatsFilterWhere(where, args, UpstreamChannelCodex, dim)
	adjust := "COALESCE(u.account_billed, 0)=0"
	if shared {
		var params []string
		for model := range discoveredQuotaPrices() {
			args = append(args, model)
			params = append(params, fmt.Sprintf("$%d", len(args)))
		}
		if len(params) > 0 {
			adjust += " OR u.model IN (" + strings.Join(params, ",") + ")"
		}
		where += ` AND COALESCE(u.quota_plan,'') IN ('','prolite') AND u.status_code>=200 AND u.status_code<300
			AND TRIM(COALESCE(u.internal_reason,''))=''`
	}
	rows, err := db.conn.QueryContext(ctx, `
		SELECT u.model, COALESCE(u.input_tokens, 0), COALESCE(u.output_tokens, 0),
		       COALESCE(u.cached_tokens, 0), u.total_tokens, u.created_at, COALESCE(m.metadata, ''), COALESCE(u.account_billed,0), `+rateSQL+`
		FROM usage_logs u LEFT JOIN codex_local_request_metadata m ON m.usage_log_id=u.id
		WHERE u.inbound_endpoint='codex-local' AND (`+adjust+`) AND `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var requests []localQuotaAdjustment
	for rows.Next() {
		log := UsageLog{InboundEndpoint: localusage.Endpoint}
		var at any
		var metadata string
		var rate float64
		if err := rows.Scan(&log.Model, &log.InputTokens, &log.OutputTokens, &log.CachedTokens, &log.TotalTokens, &at, &metadata, &log.AccountBilled, &rate); err != nil {
			return nil, err
		}
		log.CreatedAt, err = parseDBTimeValue(at)
		if err != nil {
			return nil, err
		}
		log.LocalRequestMetadata = parseLocalRequestMetadata(metadata)
		log.populateLocalAPIReference()
		// The SQL aggregates already include the recorded amount. Add
		// only the difference (the full reference for unpriced requests).
		if ref := log.LocalAPIReference; ref != nil && ref.USD != log.AccountBilled {
			requests = append(requests, localQuotaAdjustment{log.Model, ref.Speed, int64(log.TotalTokens), log.CreatedAt, ref.USD - log.AccountBilled, rate})
		}
	}
	return requests, rows.Err()
}

func (db *DB) addLocalUsageToQuotaPlan(ctx context.Context, start, end time.Time, dim UsageLogFilter, plan *UsageQuotaPlan) error {
	if dim.AccountID != nil || !dim.allowsEndpoint(localusage.Endpoint) {
		return nil
	}
	requests, err := db.localQuotaAdjustments(ctx, start, end, dim, "0", false)
	if err != nil {
		return err
	}
	byModel := make(map[string]UsageModelStat, len(plan.Models))
	for _, item := range plan.Models {
		byModel[item.Model] = item
	}
	for _, request := range requests {
		item := byModel[request.model]
		item.Model = request.model
		item.Requests++
		item.Tokens += request.tokens
		item.QuotaPercent += request.cost / plan.USDPerPercent
		byModel[item.Model] = item
	}
	plan.Models = make([]UsageModelStat, 0, len(byModel))
	for _, item := range byModel {
		plan.Models = append(plan.Models, item)
	}
	return nil
}
