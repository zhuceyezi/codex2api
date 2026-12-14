package database

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/codex2api/internal/liveupdates"
)

const sharedQuotaFitVersion = 10

type sharedQuotaFit struct {
	Version       int
	PriceRevision string
	Plateau       adaptiveQuotaReading
	Pending       sharedQuotaBlock
	Blocks        []sharedQuotaBlock
	ModelRates    []UsageQuotaModelRate
}

type sharedQuotaRate struct {
	generation, from, until int64
	rate                    float64
}

var errQuotaStateChanged = errors.New("quota state changed concurrently")

// A zero rate removes only this tier's override and exposes the live fit again.
func (db *DB) SetQuotaModelRate(ctx context.Context, model, speed string, rate float64) error {
	key := quotaModelGroup(model, speed)
	if !db.adaptiveQuotaLocal || key.Model == "" || speed == "" || key.Speed != speed || rate < 0 || math.IsNaN(rate) || math.IsInf(rate, 0) || (rate > 0 && math.IsInf(1/rate, 0)) {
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
		s.ManualRates = putModelRate(s.ManualRates, UsageQuotaModelRate{sharedQuotaGroup: key, USDPerPercent: rate, Manual: true})
		err = db.saveAdaptiveQuota(ctx, previous, s, -1, 0, 0)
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
	// Rebuild partial and completed samples when a new model receives a
	// price card, even if the official quota reading has not moved yet.
	prices, err := json.Marshal(discoveredQuotaPrices())
	if err != nil {
		return err
	}
	revision := fmt.Sprintf("%x", sha256.Sum256(prices))
	replay := s.SharedFit == nil || s.SharedFit.Version < sharedQuotaFitVersion || s.SharedFit.PriceRevision != revision
	if replay {
		if s.SharedFit != nil {
			previouslyProcessed = s.Last.At
		}
		// Backfill the same blocks and rates the worker builds for live data.
		end := s.Last.At
		if len(readings) > 0 {
			end = readings[len(readings)-1].at
		}
		start := end - quotaCalibrationDays*24*60*60
		var err error
		readings, err = db.adaptiveQuotaReadings(ctx, start-1, end)
		if err != nil {
			return err
		}
		s.SharedFit = &sharedQuotaFit{Version: sharedQuotaFitVersion, PriceRevision: revision}
		s.Trial = nil
		s.DailyRates = nil
		if len(readings) > 0 {
			s.Last = adaptiveQuotaReading{}
		}
	}
	if len(readings) == 0 && !replay {
		return nil
	}
	fit := s.SharedFit
	for _, r := range readings {
		last := s.Last
		sameCycle := last.At > 0 && r.at < last.Reset && r.reset >= last.Reset-adaptiveResetToleranceSeconds && r.reset <= last.Reset+adaptiveResetToleranceSeconds
		if sameCycle {
			r.reset = last.Reset
		}
		next := adaptiveQuotaReading{r.at, r.reset, r.generation, r.used}
		s.Last, s.Anchor = next, next
		switch {
		case r.plan != adaptiveQuotaPlan || r.used >= 100:
			fit.Plateau, fit.Pending = adaptiveQuotaReading{}, sharedQuotaBlock{}
			s.Anchor = adaptiveQuotaReading{}
			continue
		case !sameCycle || r.generation != last.Generation || r.used < last.Used:
			fit.Plateau, fit.Pending = next, sharedQuotaBlock{}
			continue
		case r.at-last.At > int64(quotaMaxIdleGap/time.Second):
			// A gap inside a plateau makes its next jump unsuitable for
			// calibration. The next observed jump starts a fresh interval.
			fit.Pending = sharedQuotaBlock{}
			if r.used != last.Used {
				fit.Plateau = next
			} else {
				fit.Plateau.At = 0
			}
			continue
		case r.used == fit.Plateau.Used:
			continue
		case fit.Plateau.At == 0:
			fit.Plateau = next
			continue
		}

		plateau := fit.Plateau
		fit.Plateau = next
		end := time.Unix(r.at, 0)
		recentStart := max(plateau.At, r.at-int64(quotaMaxIdleGap/time.Second))
		recent, err := db.sharedQuotaSpend(ctx, s, time.Unix(recentStart, 0), end)
		if err != nil {
			return err
		}
		if len(recent) == 0 {
			fit.Pending = sharedQuotaBlock{}
			continue
		}
		if fit.Pending.At == 0 {
			fit.Pending.At = plateau.At
			fit.Pending.Reset = next.Reset
		}
		fit.Pending.Spend = mergeSharedQuotaSpend(fit.Pending.Spend, recent)
		if recentStart > plateau.At {
			earlier, err := db.sharedQuotaSpend(ctx, s, time.Unix(plateau.At, 0), time.Unix(recentStart, 0))
			if err != nil {
				return err
			}
			fit.Pending.Spend = mergeSharedQuotaSpend(fit.Pending.Spend, earlier)
		}
		fit.Pending.Points += r.used - plateau.Used
		if fit.Pending.Points < sharedQuotaBlockPoints {
			for _, r := range s.fittedModelRates() {
				if r.Provisional {
					point := s.dailyQuotaPoint(end)
					point.ModelRates = putModelRate(point.ModelRates, r)
				}
			}
			continue
		}

		completed := fit.Pending
		fit.Pending = sharedQuotaBlock{}
		fit.Blocks = append(fit.Blocks, sharedQuotaBlock{At: next.At, Reset: next.Reset, Points: completed.Points, Spend: completed.Spend})
		first := max(0, len(fit.Blocks)-sharedQuotaFitBlocks)
		for fit.Blocks[first].At < next.At-quotaCalibrationDays*24*60*60 {
			first++
		}
		fit.Blocks = fit.Blocks[first:]
		if len(fit.Blocks) >= 4 || s.Confirmed <= 0 {
			s.Confirmed = 1 / quotaFitCoefficients(quotaFitRows(fit.Blocks, nil), 0)[0]
			s.Calibrated = true
		}
		fit.ModelRates = fitSharedQuotaModels(fit.Blocks, 1/s.Confirmed, next.Reset)
		point := s.dailyQuotaPoint(end)
		point.USDPerPercent = s.Confirmed
		point.Samples++
		// Keep the latest fit only for tiers with spend in a completed block that day.
		for _, cost := range completed.Spend {
			for _, r := range fit.ModelRates {
				if r.sharedQuotaGroup == cost.sharedQuotaGroup && r.USDPerPercent > 0 {
					point.ModelRates = putModelRate(point.ModelRates, r)
					break
				}
			}
		}

		if next.At > previouslyProcessed {
			// Match completed history to the observed movement. The forward
			// estimate uses the fit across blocks, including older cycles.
			reconciled := sharedQuotaTotal(completed.Spend) / completed.Points
			rates = append(rates, sharedQuotaRate{generation: r.generation, from: completed.At, until: next.At, rate: reconciled},
				sharedQuotaRate{generation: r.generation, from: next.At, rate: s.Confirmed})
		}
	}
	if replay && s.Confirmed > 0 && s.Last.At > 0 {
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

func (s *adaptiveQuotaState) dailyQuotaPoint(end time.Time) *UsageQuotaDailyRate {
	day := end.In(quotaHistoryLocation).Format(time.DateOnly)
	if len(s.DailyRates) == 0 || s.DailyRates[len(s.DailyRates)-1].Date != day {
		s.DailyRates = append(s.DailyRates, UsageQuotaDailyRate{Date: day, USDPerPercent: s.Confirmed})
		if len(s.DailyRates) > quotaCalibrationDays {
			s.DailyRates = s.DailyRates[1:]
		}
	}
	return &s.DailyRates[len(s.DailyRates)-1]
}
