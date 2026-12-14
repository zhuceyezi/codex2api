package database

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	sharedQuotaBlockPoints = 5
	sharedQuotaFitBlocks   = 60
	sharedQuotaMinBlocks   = 12
)

type sharedQuotaGroup struct {
	Model string `json:"model"`
	Speed string `json:"speed"`
}

type sharedQuotaSpend struct {
	sharedQuotaGroup
	USD float64
}

type sharedQuotaBlock struct {
	At     int64
	Reset  int64
	Points float64
	Spend  []sharedQuotaSpend
}

type UsageQuotaModelRate struct {
	Manual bool `json:"manual,omitempty"`
	sharedQuotaGroup
	USDPerPercent float64 `json:"usd_per_percent"`
	Samples       int     `json:"samples"`
	Provisional   bool    `json:"provisional,omitempty"`
}

// Match the API price used by account_billed. Local logs without speed
// metadata use the same standard quote as the local usage reporter.
const sharedQuotaTierSQL = `COALESCE(NULLIF(u.billing_service_tier,''), NULLIF(u.actual_service_tier,''), NULLIF(u.service_tier,''), 'standard')`
const sharedQuotaModelSQL = `COALESCE(NULLIF(u.effective_model,''), NULLIF(u.model,''), 'unknown')`

func quotaModelGroup(model, tier string) sharedQuotaGroup {
	switch tier = strings.ToLower(strings.TrimSpace(tier)); tier {
	case "", "default", "auto":
		tier = "standard"
	case "priority":
		tier = "fast"
	}
	// Keep a discovered model's own identity even when its price card
	// falls back to a different model.
	return sharedQuotaGroup{PricingManagementModelKey(model), tier}
}

func (db *DB) sharedQuotaSpend(ctx context.Context, s adaptiveQuotaState, start, end time.Time) ([]sharedQuotaSpend, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT `+sharedQuotaModelSQL+`, `+sharedQuotaTierSQL+`, SUM(u.account_billed)
		FROM usage_logs u WHERE `+db.adaptiveQuotaSpendScope()+` AND u.channel='codex'
			AND u.status_code>=200 AND u.status_code<300 AND TRIM(COALESCE(u.internal_reason,''))=''
			AND u.created_at>=$3 AND u.created_at<$4 AND u.account_billed>0
		GROUP BY 1,2 ORDER BY 1,2`, db.adaptiveQuotaAccount, s.Last.Generation, db.timeArg(start), db.timeArg(end))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var spend []sharedQuotaSpend
	for rows.Next() {
		var model, tier string
		var usd float64
		if err := rows.Scan(&model, &tier, &usd); err != nil {
			return nil, err
		}
		if usd > 0 && !math.IsInf(usd, 0) {
			spend = mergeSharedQuotaSpend(spend, []sharedQuotaSpend{{quotaModelGroup(model, tier), usd}})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	local, err := db.localQuotaAdjustments(ctx, start, end, UsageLogFilter{}, "0", true)
	for _, req := range local {
		spend = mergeSharedQuotaSpend(spend, []sharedQuotaSpend{{quotaModelGroup(req.model, req.speed), req.cost}})
	}
	return spend, err
}

func mergeSharedQuotaSpend(total, added []sharedQuotaSpend) []sharedQuotaSpend {
	for _, spend := range added {
		index := -1
		for i, existing := range total {
			if existing.sharedQuotaGroup == spend.sharedQuotaGroup {
				index = i
				break
			}
		}
		if index < 0 {
			total = append(total, spend)
		} else {
			total[index].USD += spend.USD
		}
	}
	return total
}

func sharedQuotaTotal(spend []sharedQuotaSpend) (usd float64) {
	for _, group := range spend {
		usd += group.USD
	}
	return usd
}

func sharedQuotaModelRate(rates []UsageQuotaModelRate, group sharedQuotaGroup, fallback float64) float64 {
	for _, rate := range rates {
		if rate.sharedQuotaGroup == group {
			return rate.USDPerPercent
		}
	}
	return fallback
}

type quotaFitRow struct {
	points, total float64
	spend         []float64
}

func quotaFitRows(blocks []sharedQuotaBlock, groups []sharedQuotaGroup) []quotaFitRow {
	rows := make([]quotaFitRow, len(blocks))
	for i, block := range blocks {
		row := quotaFitRow{points: block.Points, total: sharedQuotaTotal(block.Spend), spend: make([]float64, len(groups))}
		for _, cost := range block.Spend {
			for j, group := range groups {
				if group == cost.sharedQuotaGroup {
					row.spend[j] += cost.USD
					break
				}
			}
		}
		rows[i] = row
	}
	return rows
}

// Fit points per dollar through the origin. A Huber loss at one point
// limits the effect of lagged readings or usage missing from the ledger.
func quotaFitCoefficients(rows []quotaFitRow, baseline float64) []float64 {
	columns := len(rows[0].spend)
	coefficients := make([]float64, max(1, columns))
	if columns == 0 {
		var points, dollars float64
		for _, row := range rows {
			points += row.points
			dollars += row.total
		}
		baseline = points / dollars
	}
	for i := range coefficients {
		coefficients[i] = baseline
	}
	for range 96 {
		maxChange := 0.0
		for j, coefficient := range coefficients {
			var numerator, denominator float64
			for _, row := range rows {
				x := row.total
				if columns > 0 {
					x = row.spend[j]
				}
				residual := row.points - quotaFitPrediction(row, coefficients, baseline)
				weight := 1 / max(1, math.Abs(residual))
				numerator += weight * x * residual
				denominator += weight * x * x
			}
			if denominator == 0 {
				continue
			}
			next := min(4*baseline, max(0.15*baseline, coefficient+numerator/denominator))
			coefficients[j] = next
			maxChange = max(maxChange, math.Abs(next-coefficient))
		}
		if maxChange < baseline*0.0001 {
			break
		}
	}
	return coefficients
}

func quotaFitPrediction(row quotaFitRow, coefficients []float64, baseline float64) float64 {
	if len(row.spend) == 0 {
		return row.total * coefficients[0]
	}
	points := row.total * baseline
	for i, usd := range row.spend {
		points += usd * (coefficients[i] - baseline)
	}
	return points
}

type quotaFitCoverage struct {
	samples int
	usd     float64
	low     float64
	high    float64
}

func quotaGroupsForFit(blocks []sharedQuotaBlock) ([]sharedQuotaGroup, map[sharedQuotaGroup]int) {
	coverage := make(map[sharedQuotaGroup]quotaFitCoverage)
	for _, block := range blocks {
		total := sharedQuotaTotal(block.Spend)
		for _, cost := range block.Spend {
			c, exists := coverage[cost.sharedQuotaGroup]
			share := cost.USD / total
			if !exists {
				c.low = share
			}
			c.low, c.high = min(c.low, share), max(c.high, share)
			c.usd += cost.USD
			if share >= 0.10 {
				c.samples++
			}
			coverage[cost.sharedQuotaGroup] = c
		}
	}
	var groups []sharedQuotaGroup
	counts := make(map[sharedQuotaGroup]int)
	for group, c := range coverage {
		if c.samples >= 4 && (c.samples < len(blocks) || c.high-c.low >= 0.15) {
			groups = append(groups, group)
			counts[group] = c.samples
		}
	}
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if coverage[a].usd != coverage[b].usd {
			return coverage[a].usd > coverage[b].usd
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Speed < b.Speed
	})
	return groups[:min(len(groups), len(blocks)/4)], counts
}

func fitMixedSharedQuotaModels(blocks []sharedQuotaBlock, fallback float64) []UsageQuotaModelRate {
	if len(blocks) < sharedQuotaMinBlocks {
		return nil
	}
	// Distribute validation blocks through the history so a model launched
	// recently can have samples on both sides of the fit.
	var training, validation []sharedQuotaBlock
	for i, block := range blocks {
		if (len(blocks)-1-i)%3 == 0 {
			validation = append(validation, block)
		} else {
			training = append(training, block)
		}
	}
	groups, _ := quotaGroupsForFit(training)
	if len(groups) == 0 {
		return nil
	}
	rows := quotaFitRows(blocks, groups)
	trainBaseline := quotaFitCoefficients(quotaFitRows(training, nil), 0)[0]
	train := quotaFitCoefficients(quotaFitRows(training, groups), trainBaseline)
	var flatError, splitError float64
	for _, row := range quotaFitRows(validation, groups) {
		flatError += math.Abs(row.points - row.total*trainBaseline)
		splitError += math.Abs(row.points - quotaFitPrediction(row, train, trainBaseline))
	}
	if splitError >= 0.9*flatError {
		return nil
	}

	rates := quotaFitCoefficients(rows, fallback)
	_, counts := quotaGroupsForFit(blocks)
	result := make([]UsageQuotaModelRate, 0, len(groups))
	for i, group := range groups {
		rate := rates[i]
		if rate <= 0.151*fallback || rate >= 3.99*fallback || math.Abs(math.Log(rate/train[i])) > math.Log(1.3) {
			// The rates were estimated jointly. Use the shared rate until
			// all included terms have stable estimates.
			return nil
		}
		result = append(result, UsageQuotaModelRate{
			sharedQuotaGroup: group, USDPerPercent: 1 / rate, Samples: counts[group],
		})
	}
	return result
}

// Isolate the dominant model's movement after accounting for its peers.
// For a missing rate with independently fitted peers, require the majority
// of dollars and at least 80% of the points. Keep the stricter 95% dollar
// threshold for replacing an existing fit or using a blended peer rate.
func dominantQuotaSpend(block sharedQuotaBlock, rates []UsageQuotaModelRate, blended float64) (sharedQuotaSpend, float64, bool) {
	total := sharedQuotaTotal(block.Spend)
	for _, cost := range block.Spend {
		if cost.USD <= .50*total || (cost.USD < .95*total && sharedQuotaModelRate(rates, cost.sharedQuotaGroup, 0) > 0) {
			continue
		}
		points := block.Points
		for _, other := range block.Spend {
			if other.sharedQuotaGroup == cost.sharedQuotaGroup {
				continue
			}
			rate := sharedQuotaModelRate(rates, other.sharedQuotaGroup, 0)
			if rate <= 0 {
				if cost.USD < .95*total || blended <= 0 {
					return sharedQuotaSpend{}, 0, false
				}
				rate = blended
			}
			points -= other.USD / rate
		}
		return cost, points, points >= .8*block.Points
	}
	return sharedQuotaSpend{}, 0, false
}

func (s adaptiveQuotaState) currentModelRates() []UsageQuotaModelRate {
	rates := s.fittedModelRates()
	if len(s.ManualRates) == 0 {
		return rates
	}
	rates = append([]UsageQuotaModelRate(nil), rates...)
	for _, manual := range s.ManualRates {
		rates = putModelRate(rates, manual)
	}
	return rates
}

func putModelRate(rates []UsageQuotaModelRate, item UsageQuotaModelRate) []UsageQuotaModelRate {
	for i, r := range rates {
		if r.sharedQuotaGroup == item.sharedQuotaGroup {
			if item.USDPerPercent == 0 {
				return append(rates[:i], rates[i+1:]...)
			}
			rates[i] = item
			return rates
		}
	}
	if item.USDPerPercent == 0 {
		return rates
	}
	return append(rates, item)
}

// Preview a new tier from a continuous partial block. Never train on this
// preview, replace an established rate, or carry it over a reset.
func (s adaptiveQuotaState) fittedModelRates() []UsageQuotaModelRate {
	fit := s.SharedFit
	if fit == nil {
		return nil
	}
	pending := fit.Pending
	if pending.Reset != s.Last.Reset || pending.Points < minAdaptiveQuotaMovement {
		return fit.ModelRates
	}
	cost, points, ok := dominantQuotaSpend(pending, fit.ModelRates, 0)
	if !ok || sharedQuotaModelRate(fit.ModelRates, cost.sharedQuotaGroup, 0) > 0 {
		return fit.ModelRates
	}
	return append(fit.ModelRates, UsageQuotaModelRate{
		sharedQuotaGroup: cost.sharedQuotaGroup, USDPerPercent: cost.USD / points, Samples: 1, Provisional: true,
	})
}

func fitSharedQuotaModels(blocks []sharedQuotaBlock, fallback float64, reset int64) []UsageQuotaModelRate {
	rates := fitMixedSharedQuotaModels(blocks, fallback)
	type modelEvidence struct {
		reset       int64
		usd, points float64
		samples     int
	}
	evidence := make(map[sharedQuotaGroup]modelEvidence)
	for _, block := range blocks {
		cost, points, ok := dominantQuotaSpend(block, rates, 1/fallback)
		if !ok {
			continue
		}
		sample := evidence[cost.sharedQuotaGroup]
		if sample.reset != block.Reset {
			sample = modelEvidence{reset: block.Reset}
		}
		sample.usd += cost.USD
		sample.points += points
		sample.samples++
		evidence[cost.sharedQuotaGroup] = sample
	}
	for i, rate := range rates {
		if sample, ok := evidence[rate.sharedQuotaGroup]; ok {
			if sample.reset == reset {
				rates[i].USDPerPercent = sample.usd / sample.points
				rates[i].Samples = sample.samples
			}
			delete(evidence, rate.sharedQuotaGroup)
		}
	}
	for group, sample := range evidence {
		rates = append(rates, UsageQuotaModelRate{
			sharedQuotaGroup: group, USDPerPercent: sample.usd / sample.points, Samples: sample.samples,
		})
	}
	sort.Slice(rates, func(i, j int) bool {
		if rates[i].Model != rates[j].Model {
			return rates[i].Model < rates[j].Model
		}
		return rates[i].Speed < rates[j].Speed
	})
	return rates
}
