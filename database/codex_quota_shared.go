package database

import (
	"context"
	"math"
	"time"

	"github.com/codex2api/internal/liveupdates"
)

// Keep the first reading of each integer plateau. Its successor bounds one
// measured increase, including requests made while the gauge was unchanged.
type sharedQuotaFit struct {
	Version      int
	Plateau      adaptiveQuotaReading
	From         int64
	Cost, Points float64
	Increases    int
	JumpLoss     sharedQuotaJumpLoss
}

type sharedQuotaRate struct {
	generation, from, until int64
	rate                    float64
}

// For a one-point jump with spend c and points per dollar k, loss is
// (c*k - 1)^2. Its weighted least-squares minimizer is sum(c)/sum(c*c).
type sharedQuotaJumpLoss struct {
	Cost, CostSquared float64
}

func (loss *sharedQuotaJumpLoss) observe(rate, cost float64) float64 {
	if rate <= 0 || cost <= 0 || math.IsNaN(cost) || math.IsInf(cost, 0) {
		return rate
	}
	if loss.Cost == 0 {
		// One prior observation at the current rate for a stable first update.
		loss.Cost, loss.CostSquared = rate, rate*rate
	}
	const decay = 0.75
	loss.Cost = decay*loss.Cost + cost
	loss.CostSquared = decay*loss.CostSquared + cost*cost
	return loss.CostSquared / loss.Cost
}

func (db *DB) advanceSharedQuota(ctx context.Context, s adaptiveQuotaState, stored string, readings []quotaObservation) error {
	var rates []sharedQuotaRate
	if s.SharedFit == nil || s.SharedFit.Version < 3 {
		// A v2 completed batch already established the current rate. Replay
		// only its pending observations, starting at the batch's real anchor.
		end, reset := s.Last.At, s.Last.Reset
		if len(readings) > 0 {
			last := readings[len(readings)-1]
			end, reset = last.at, last.reset
		}
		start := reset - int64(adaptiveQuotaWeek/time.Second)
		if s.SharedFit != nil && s.SharedFit.Version == 2 && s.SharedFit.From > start {
			start = s.SharedFit.From
		}
		var err error
		readings, err = db.adaptiveQuotaReadings(ctx, start-1, end)
		if err != nil || len(readings) == 0 {
			return err
		}
		s.SharedFit = &sharedQuotaFit{Version: 3}
		s.Trial = nil
	}
	if len(readings) == 0 {
		return nil
	}
	fit := s.SharedFit
	for _, r := range readings {
		last := s.Last
		sameCycle := fit.Plateau.At > 0 && r.at < last.Reset && r.reset >= last.Reset-adaptiveResetToleranceSeconds && r.reset <= last.Reset+adaptiveResetToleranceSeconds
		if sameCycle {
			r.reset = last.Reset
		}
		next := adaptiveQuotaReading{r.at, r.reset, r.generation, r.used}
		s.Last, s.Anchor = next, next
		if r.plan != adaptiveQuotaPlan || r.used >= 100 {
			*fit = sharedQuotaFit{Version: 3}
			s.Anchor = adaptiveQuotaReading{}
			continue
		}
		if !sameCycle || r.generation != last.Generation || r.used < last.Used {
			*fit = sharedQuotaFit{Version: 3, Plateau: next, From: next.At}
			continue
		}
		if r.used == fit.Plateau.Used {
			continue
		}

		// A jump across a long observation gap or with no nearby recorded
		// traffic may include usage outside this ledger. Leave it unassigned.
		if r.at-last.At > int64(quotaMaxSampleSpan/time.Second) {
			*fit = sharedQuotaFit{Version: 3, Plateau: next, From: next.At, JumpLoss: fit.JumpLoss}
			continue
		}
		end := time.Unix(r.at, 0)
		start := time.Unix(fit.Plateau.At, 0)
		recentStart := max(fit.Plateau.At, r.at-int64(quotaMaxIdleGap/time.Second))
		recent, err := db.adaptiveQuotaTailCost(ctx, s, time.Unix(recentStart, 0), end)
		if err != nil {
			return err
		}
		if recent <= 0 {
			*fit = sharedQuotaFit{Version: 3, Plateau: next, From: next.At, JumpLoss: fit.JumpLoss}
			continue
		}
		cost := recent
		if recentStart > fit.Plateau.At {
			earlier, err := db.adaptiveQuotaTailCost(ctx, s, start, time.Unix(recentStart, 0))
			if err != nil {
				return err
			}
			cost += earlier
		}
		delta := r.used - fit.Plateau.Used
		if delta == 1 {
			s.Confirmed = fit.JumpLoss.observe(s.Confirmed, cost)
			s.Calibrated = true
			rates = append(rates, sharedQuotaRate{generation: r.generation, from: next.At, rate: s.Confirmed})
		}
		fit.Increases++
		fit.Cost += cost
		fit.Points += delta
		fit.Plateau = next
		if fit.Points >= minAdaptiveQuotaMovement && fit.Increases >= 2 {
			rate := fit.Cost / fit.Points
			if rate > 0 && !math.IsNaN(rate) && !math.IsInf(rate, 0) {
				// Reconcile completed history without changing the forward fit.
				rates = append(rates, sharedQuotaRate{generation: r.generation, from: fit.From, until: next.At, rate: rate},
					sharedQuotaRate{generation: r.generation, from: next.At, rate: s.Confirmed})
			}
			*fit = sharedQuotaFit{Version: 3, Plateau: next, From: next.At, JumpLoss: fit.JumpLoss}
		}
	}
	if err := db.saveAdaptiveQuota(ctx, stored, s, -1, 0, 0, rates...); err != nil {
		return err
	}
	liveupdates.Publish(liveupdates.Usage, 0)
	if len(rates) > 0 {
		liveupdates.PublishImmediate(liveupdates.Usage, 0)
	}
	return nil
}
