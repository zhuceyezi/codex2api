package database

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/codex2api/internal/liveupdates"
)

const sharedQuotaFitVersion = 5
const sharedQuotaJumpWindow = 10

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
	Seed        float64 `json:",omitempty"`
	SeedAt      int64   `json:",omitempty"`
	RecentCosts []float64
}

func (loss *sharedQuotaJumpLoss) observe(rate, cost float64) float64 {
	if cost <= 0 || math.IsNaN(cost) || math.IsInf(cost, 0) {
		return rate
	}
	loss.RecentCosts = append(loss.RecentCosts, cost)
	if len(loss.RecentCosts) > sharedQuotaJumpWindow {
		loss.RecentCosts = loss.RecentCosts[len(loss.RecentCosts)-sharedQuotaJumpWindow:]
	}

	// Rebuild from the small window so an expired jump has zero influence.
	const decay = 0.75
	var sum, squared float64
	for i := len(loss.RecentCosts); i < sharedQuotaJumpWindow; i++ {
		sum = decay*sum + loss.Seed
		squared = decay*squared + loss.Seed*loss.Seed
	}
	for _, c := range loss.RecentCosts {
		sum = decay*sum + c
		squared = decay*squared + c*c
	}
	return squared / sum
}

var errQuotaStateChanged = errors.New("quota state changed concurrently")

func (db *DB) SetSharedQuotaRate(ctx context.Context, rate float64) error {
	if !db.adaptiveQuotaLocal || rate <= 0 || math.IsNaN(rate) || math.IsInf(rate*rate*sharedQuotaJumpWindow, 0) {
		return errors.New("invalid shared quota rate")
	}
	for {
		s, previous, err := db.loadAdaptiveQuota(ctx)
		if err != nil {
			return err
		}
		if s.SharedFit == nil {
			return errors.New("shared quota readings unavailable")
		}
		now := time.Now()
		s.Confirmed, s.Trial = rate, nil
		fit := s.SharedFit
		fit.From, fit.Cost, fit.Points, fit.Increases = now.Unix(), 0, 0, 0
		fit.JumpLoss = sharedQuotaJumpLoss{Seed: rate, SeedAt: now.Unix()}
		day := now.In(quotaHistoryLocation).Format(time.DateOnly)
		if len(s.DailyRates) == 0 || s.DailyRates[len(s.DailyRates)-1].Date != day {
			s.DailyRates = append(s.DailyRates, UsageQuotaDailyRate{Date: day})
		}
		s.DailyRates[len(s.DailyRates)-1].USDPerPercent = rate
		err = db.saveAdaptiveQuota(ctx, previous, s, -1, 0, 0, sharedQuotaRate{generation: s.Last.Generation, from: now.Unix(), rate: rate})
		if errors.Is(err, errQuotaStateChanged) {
			continue
		}
		if err == nil {
			liveupdates.Publish(liveupdates.Usage, 0)
			liveupdates.PublishImmediate(liveupdates.Usage, 0)
		}
		return err
	}
}

func (db *DB) advanceSharedQuota(ctx context.Context, s adaptiveQuotaState, stored string, readings []quotaObservation) error {
	var rates []sharedQuotaRate
	var previouslyProcessed int64
	if s.SharedFit == nil || s.SharedFit.Version < sharedQuotaFitVersion {
		if s.SharedFit != nil {
			previouslyProcessed = s.Last.At
		}
		// Replay retained observations to reconstruct the same daily rates the live fit produces.
		end := s.Last.At
		if previouslyProcessed == 0 && len(readings) > 0 {
			end = readings[len(readings)-1].at
		}
		start := end - quotaCalibrationDays*24*60*60
		var err error
		readings, err = db.adaptiveQuotaReadings(ctx, start-1, end)
		if err != nil || len(readings) == 0 {
			return err
		}
		s.SharedFit = &sharedQuotaFit{Version: sharedQuotaFitVersion}
		s.Trial = nil
		s.DailyRates = nil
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
			*fit = sharedQuotaFit{Version: sharedQuotaFitVersion}
			s.Anchor = adaptiveQuotaReading{}
			continue
		}
		if !sameCycle || r.generation != last.Generation || r.used < last.Used {
			*fit = sharedQuotaFit{Version: sharedQuotaFitVersion, Plateau: next, From: next.At}
			continue
		}
		if r.used == fit.Plateau.Used {
			continue
		}

		if fit.Plateau.At < fit.JumpLoss.SeedAt {
			fit.Plateau, fit.From = next, next.At
			continue
		}
		// A jump across a long observation gap or with no nearby recorded
		// traffic may include usage outside this ledger. Leave it unassigned.
		if r.at-last.At > int64(quotaMaxSampleSpan/time.Second) {
			*fit = sharedQuotaFit{Version: sharedQuotaFitVersion, Plateau: next, From: next.At, JumpLoss: fit.JumpLoss}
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
			*fit = sharedQuotaFit{Version: sharedQuotaFitVersion, Plateau: next, From: next.At, JumpLoss: fit.JumpLoss}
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
			day := end.In(quotaHistoryLocation).Format(time.DateOnly)
			if len(s.DailyRates) == 0 || s.DailyRates[len(s.DailyRates)-1].Date != day {
				s.DailyRates = append(s.DailyRates, UsageQuotaDailyRate{Date: day})
				if len(s.DailyRates) > quotaCalibrationDays {
					s.DailyRates = s.DailyRates[1:]
				}
			}
			point := &s.DailyRates[len(s.DailyRates)-1]
			point.USDPerPercent = s.Confirmed
			point.Samples++
			if next.At > previouslyProcessed {
				rates = append(rates, sharedQuotaRate{generation: r.generation, from: next.At, rate: s.Confirmed})
			}
		}
		fit.Increases++
		fit.Cost += cost
		fit.Points += delta
		fit.Plateau = next
		if fit.Points >= minAdaptiveQuotaMovement && fit.Increases >= 2 {
			rate := fit.Cost / fit.Points
			if next.At > previouslyProcessed && s.Confirmed > 0 && rate > 0 && !math.IsNaN(rate) && !math.IsInf(rate, 0) {
				// Reconcile completed history without changing the forward fit.
				rates = append(rates, sharedQuotaRate{generation: r.generation, from: fit.From, until: next.At, rate: rate},
					sharedQuotaRate{generation: r.generation, from: next.At, rate: s.Confirmed})
			}
			*fit = sharedQuotaFit{Version: sharedQuotaFitVersion, Plateau: next, From: next.At, JumpLoss: fit.JumpLoss}
		}
	}
	if s.Confirmed <= 0 {
		return nil
	}
	if previouslyProcessed > 0 && s.Last.At == previouslyProcessed {
		rates = append(rates, sharedQuotaRate{generation: s.Last.Generation, from: s.Last.At, rate: s.Confirmed})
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
