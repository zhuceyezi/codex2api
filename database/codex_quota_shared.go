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
	Version int
	// Spend between the last old reading and the first new reading at From.
	StartBracket *float64
	Plateau      adaptiveQuotaReading
	From         int64
	Cost, Points float64
	Increases    int
}

type sharedQuotaRate struct {
	generation, from int64
	rate             float64
}

func (db *DB) advanceSharedQuota(ctx context.Context, s adaptiveQuotaState, stored string, readings []quotaObservation) error {
	var rates []sharedQuotaRate
	if s.SharedFit == nil || s.SharedFit.Version < 2 {
		// Replay this cycle on upgrade so historical requests use the same
		// pool and time boundaries as newly arriving observations.
		end := s.Last.At
		reset := s.Last.Reset
		if len(readings) > 0 {
			last := readings[len(readings)-1]
			end, reset = last.at, last.reset
		}
		var err error
		readings, err = db.adaptiveQuotaReadings(ctx, reset-int64(adaptiveQuotaWeek/time.Second)-1, end)
		if err != nil || len(readings) == 0 {
			return err
		}
		s.SharedFit = &sharedQuotaFit{Version: 2}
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
			*fit = sharedQuotaFit{Version: 2}
			s.Anchor = adaptiveQuotaReading{}
			continue
		}
		if !sameCycle || r.generation != last.Generation || r.used < last.Used {
			*fit = sharedQuotaFit{Version: 2, Plateau: next, From: next.At}
			continue
		}
		if r.used == fit.Plateau.Used {
			continue
		}

		// A jump across a long observation gap or with no nearby recorded
		// traffic may include usage outside this ledger. Leave it unassigned.
		if r.at-last.At > int64(quotaMaxSampleSpan/time.Second) {
			*fit = sharedQuotaFit{Version: 2, Plateau: next, From: next.At}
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
			*fit = sharedQuotaFit{Version: 2, Plateau: next, From: next.At}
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
		// For a one-point increase, the crossing happened somewhere between
		// the two polls. Use the midpoint in spend when estimating the
		// forward rate. Historical attribution still uses the full ledger.
		var endBracket *float64
		if r.used-last.Used == 1 {
			spend := cost
			if last.At != fit.Plateau.At {
				spend, err = db.adaptiveQuotaTailCost(ctx, s, time.Unix(last.At, 0), end)
				if err != nil {
					return err
				}
			}
			endBracket = &spend
		}
		fit.Increases++
		fit.Cost += cost
		fit.Points += r.used - fit.Plateau.Used
		fit.Plateau = next
		if fit.Points >= minAdaptiveQuotaMovement && fit.Increases >= 2 {
			rate := fit.Cost / fit.Points
			if rate > 0 && !math.IsNaN(rate) && !math.IsInf(rate, 0) {
				rates = append(rates, sharedQuotaRate{r.generation, fit.From, rate})
				forward := rate
				if fit.StartBracket != nil && endBracket != nil {
					forward = (fit.Cost + (*fit.StartBracket-*endBracket)/2) / fit.Points
				}
				rates = append(rates, sharedQuotaRate{r.generation, next.At, forward})
				s.Confirmed, s.Calibrated = forward, true
			}
			*fit = sharedQuotaFit{Version: 2, Plateau: next, From: next.At, StartBracket: endBracket}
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
