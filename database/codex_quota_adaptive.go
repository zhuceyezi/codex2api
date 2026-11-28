package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/internal/liveupdates"
	"github.com/codex2api/internal/localusage"
)

const adaptiveQuotaPlan = "prolite"

func (db *DB) AdaptiveCodexQuotaAccount() int64 {
	return db.adaptiveQuotaAccount
}

type adaptiveQuotaReading struct {
	At, Reset, Generation int64
	Used                  float64
}

type adaptiveQuotaEvidence struct {
	Cost, Points float64
	At           int64
}

type adaptiveQuotaState struct {
	Last, Anchor adaptiveQuotaReading
	Confirmed    float64
	Calibrated   bool
	CycleSeeded  bool
	DailyRates   []UsageQuotaDailyRate `json:",omitempty"`
	SharedFit    *sharedQuotaFit
	Trial        *adaptiveQuotaEvidence
}

func (s adaptiveQuotaState) rate() float64 {
	if s.Trial != nil {
		return s.Trial.Cost / s.Trial.Points
	}
	return s.Confirmed
}

const (
	quotaRoundingPoints      = 1.0 // error in the difference of two integer readings
	minAdaptiveQuotaMovement = 3
)

// Each interval contains a separate batch of requests. A confirmation must
// fit both intervals as well as the longer interval between their outer readings.
func (s *adaptiveQuotaState) evaluateQuotaInterval(cost, points float64, at int64) (changed bool, removeTrialAt int64) {
	oldPoints := cost / s.Confirmed
	if points <= 0 || math.Max(points, oldPoints) < minAdaptiveQuotaMovement {
		return false, 0
	}
	if s.Trial == nil {
		if math.Abs(points-oldPoints) > quotaRoundingPoints+0.25 {
			s.Trial = &adaptiveQuotaEvidence{Cost: cost, Points: points, At: at}
			return true, 0
		}
		return false, 0
	}
	first := *s.Trial
	totalCost, totalPoints := first.Cost+cost, first.Points+points
	lo := max((points-quotaRoundingPoints)/cost, (first.Points-quotaRoundingPoints)/first.Cost, (totalPoints-quotaRoundingPoints)/totalCost)
	hi := min((points+quotaRoundingPoints)/cost, (first.Points+quotaRoundingPoints)/first.Cost, (totalPoints+quotaRoundingPoints)/totalCost)
	oldRate := 1 / s.Confirmed
	s.Trial = nil
	if lo > hi || (lo <= oldRate && oldRate <= hi) ||
		(first.Points-first.Cost*oldRate)*(points-cost*oldRate) <= 0 {
		return false, first.At
	}
	s.Confirmed = 1 / min(hi, max(lo, totalPoints/totalCost))
	s.Calibrated = true
	return true, 0
}

func (db *DB) loadAdaptiveQuota(ctx context.Context) (adaptiveQuotaState, string, error) {
	var state adaptiveQuotaState
	var stored string
	err := db.conn.QueryRowContext(ctx, `SELECT state FROM codex_adaptive_quota WHERE account_id=$1`, db.adaptiveQuotaAccount).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return state, "", nil
	}
	if err != nil {
		return state, "", err
	}
	err = json.Unmarshal([]byte(stored), &state)
	return state, stored, err
}

func (db *DB) saveAdaptiveQuota(ctx context.Context, previous string, s adaptiveQuotaState, rateFrom, deleteAt, deleteGeneration int64, fitted ...sharedQuotaRate) error {
	encoded, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return db.withSQLiteWriteLock(ctx, func() error {
		tx, err := db.conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(ctx, `INSERT INTO codex_adaptive_quota (account_id,state)
			VALUES($1,$2) ON CONFLICT(account_id) DO UPDATE SET state=excluded.state
			WHERE codex_adaptive_quota.state=$3`, db.adaptiveQuotaAccount, string(encoded), previous)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		if deleteAt > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM codex_adaptive_quota_rates
				WHERE account_id=$1 AND generation=$2 AND effective_at=$3`,
				db.adaptiveQuotaAccount, deleteGeneration, db.timeArg(time.Unix(deleteAt, 0))); err != nil {
				return err
			}
		}
		if s.CycleSeeded && rateFrom == adaptiveQuotaCycleSeed {
			cycleStart := s.Last.Reset - int64(adaptiveQuotaWeek/time.Second)
			timeType := "TIMESTAMPTZ"
			if db.isSQLite() {
				timeType = "TEXT"
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO codex_adaptive_quota_rates
				(account_id,generation,effective_at,usd_per_percent)
				SELECT DISTINCT account_id,generation,CAST($2 AS `+timeType+`),CAST($3 AS DOUBLE PRECISION)
				FROM codex_weekly_quota_observations
				WHERE account_id=$1 AND plan='prolite' AND reset_at BETWEEN $4 AND $5
					AND observed_at>=$6 AND observed_at<=$7
				ON CONFLICT(account_id,generation,effective_at)
				DO UPDATE SET usd_per_percent=excluded.usd_per_percent`, db.adaptiveQuotaAccount,
				db.timeArg(time.Unix(cycleStart, 0)), s.Confirmed, s.Last.Reset-adaptiveResetToleranceSeconds,
				s.Last.Reset+adaptiveResetToleranceSeconds, cycleStart, s.Last.At); err != nil {
				return err
			}
		}
		if rateFrom >= 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO codex_adaptive_quota_rates
				(account_id,generation,effective_at,usd_per_percent) VALUES($1,$2,$3,$4)
				ON CONFLICT(account_id,generation,effective_at) DO NOTHING`,
				db.adaptiveQuotaAccount, s.Last.Generation, db.timeArg(time.Unix(rateFrom, 0)), s.rate()); err != nil {
				return err
			}
		}
		for _, rate := range fitted {
			if rate.until > rate.from {
				if _, err := tx.ExecContext(ctx, `UPDATE codex_adaptive_quota_rates SET usd_per_percent=$1
					WHERE account_id=$2 AND generation=$3 AND effective_at>$4 AND effective_at<$5`,
					rate.rate, db.adaptiveQuotaAccount, rate.generation, db.timeArg(time.Unix(rate.from, 0)), db.timeArg(time.Unix(rate.until, 0))); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO codex_adaptive_quota_rates
				(account_id,generation,effective_at,usd_per_percent) VALUES($1,$2,$3,$4)
				ON CONFLICT(account_id,generation,effective_at) DO UPDATE SET usd_per_percent=excluded.usd_per_percent`,
				db.adaptiveQuotaAccount, rate.generation, db.timeArg(time.Unix(rate.from, 0)), rate.rate); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

func (db *DB) adaptiveQuotaReadings(ctx context.Context, after, before int64) ([]quotaObservation, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT generation,observed_at,reset_at,plan,used_percent
		FROM codex_weekly_quota_observations WHERE account_id=$1 AND observed_at>$2 AND observed_at<=$3
		ORDER BY observed_at`, db.adaptiveQuotaAccount, after, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var readings []quotaObservation
	for rows.Next() {
		r := quotaObservation{account: db.adaptiveQuotaAccount}
		if err := rows.Scan(&r.generation, &r.at, &r.reset, &r.plan, &r.used); err != nil {
			return nil, err
		}
		readings = append(readings, r)
	}
	return readings, rows.Err()
}

func (db *DB) startAdaptiveCodexQuota() {
	db.adaptiveQuotaAccount, _ = strconv.ParseInt(strings.TrimSpace(os.Getenv("CODEX_ADAPTIVE_QUOTA_ACCOUNT_ID")), 10, 64)
	if db.adaptiveQuotaAccount <= 0 {
		return
	}
	localAccount, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("CODEX_LOCAL_USAGE_SHARED_QUOTA_ACCOUNT_ID")), 10, 64)
	db.adaptiveQuotaLocal = localAccount == db.adaptiveQuotaAccount && localUsageQuotaPlan() == adaptiveQuotaPlan
	db.logWg.Add(1)
	go func() {
		defer db.logWg.Done()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-db.logStop:
				return
			case now := <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				err := db.advanceAdaptiveQuota(ctx, now)
				cancel()
				if err != nil {
					log.Printf("更新 Pro Lite 额度换算失败: %v", err)
				}
			}
		}
	}()
}

func (db *DB) advanceAdaptiveQuota(ctx context.Context, now time.Time) error {
	s, stored, err := db.loadAdaptiveQuota(ctx)
	if err != nil {
		return err
	}
	// The recorder and the request ledger have separate queues.
	settled := now.Add(-max(30*time.Second, 2*time.Duration(db.GetUsageLogFlushIntervalSeconds())*time.Second)).Unix()
	after := s.Last.At
	if after == 0 {
		after = now.Add(-48 * time.Hour).Unix()
	}
	readings, err := db.adaptiveQuotaReadings(ctx, after, settled)
	if err != nil {
		return err
	}
	if stored == "" {
		if len(readings) == 0 {
			return nil
		}
		r := readings[len(readings)-1]
		plans, err := db.codexQuotaCalibrations(ctx, now)
		if err != nil {
			return err
		}
		if db.adaptiveQuotaLocal && db.GetUsageLogMode() == UsageLogModeFull && r.plan == adaptiveQuotaPlan {
			s.Confirmed = plans[adaptiveQuotaPlan].USDPerPercent
			return db.advanceSharedQuota(ctx, s, stored, readings)
		}
		if r.plan != adaptiveQuotaPlan || plans[adaptiveQuotaPlan].USDPerPercent <= 0 {
			return nil
		}
		reading := adaptiveQuotaReading{r.at, r.reset, r.generation, r.used}
		s = adaptiveQuotaState{Last: reading, Anchor: reading, Confirmed: plans[adaptiveQuotaPlan].USDPerPercent}
		if err := db.saveAdaptiveQuota(ctx, "", s, 0, 0, 0); err != nil {
			return err
		}
		liveupdates.Publish(liveupdates.Usage, 0)
		liveupdates.PublishImmediate(liveupdates.Usage, 0)
		return nil
	}
	if db.adaptiveQuotaLocal && db.GetUsageLogMode() == UsageLogModeFull {
		return db.advanceSharedQuota(ctx, s, stored, readings)
	}
	if !s.CycleSeeded && !s.Calibrated && s.Trial == nil {
		seeded, err := db.seedQuotaFromCycle(ctx, now, &s)
		if err != nil {
			return err
		}
		if seeded {
			if err := db.saveAdaptiveQuota(ctx, stored, s, adaptiveQuotaCycleSeed, 0, 0); err != nil {
				return err
			}
			liveupdates.Publish(liveupdates.Usage, 0)
			liveupdates.PublishImmediate(liveupdates.Usage, 0)
			return nil
		}
	}
	for _, r := range readings {
		previousState := s
		rateFrom, deleteAt, err := db.applyAdaptiveQuotaReading(ctx, &s, r)
		if err != nil {
			return err
		}
		if err := db.saveAdaptiveQuota(ctx, stored, s, rateFrom, deleteAt, previousState.Last.Generation); err != nil {
			return err
		}
		s, stored, err = db.loadAdaptiveQuota(ctx)
		if err != nil {
			return err
		}
		if s.Last.At != r.at {
			break
		}
		liveupdates.Publish(liveupdates.Usage, 0)
		if rateFrom >= 0 || deleteAt > 0 {
			liveupdates.PublishImmediate(liveupdates.Usage, 0)
		}
	}
	return nil
}

func (db *DB) applyAdaptiveQuotaReading(ctx context.Context, s *adaptiveQuotaState, r quotaObservation) (rateFrom, deleteAt int64, err error) {
	rateFrom = -1
	last, anchor := s.Last, s.Anchor
	sameReset := r.at < last.Reset && r.reset >= last.Reset-adaptiveResetToleranceSeconds &&
		r.reset <= last.Reset+adaptiveResetToleranceSeconds
	if sameReset {
		// Reset timestamps inferred from response headers can wobble by a few seconds.
		r.reset = last.Reset
	}
	s.Last = adaptiveQuotaReading{r.at, r.reset, r.generation, r.used}
	if r.plan != adaptiveQuotaPlan || r.generation != last.Generation || !sameReset ||
		r.used < last.Used || last.Used >= 100 || r.used >= 100 ||
		anchor.At == 0 || r.at-anchor.At > int64(quotaMaxSampleSpan/time.Second) ||
		(s.Trial != nil && r.at-s.Trial.At > int64(quotaMaxSampleSpan/time.Second)) {
		if s.Trial != nil {
			deleteAt, s.Trial = s.Trial.At, nil
		}
		s.Anchor = adaptiveQuotaReading{}
		if r.plan == adaptiveQuotaPlan && r.used < 100 {
			s.Anchor = s.Last
			if r.generation != last.Generation {
				s.Calibrated = false
				rateFrom = r.at
			}
		}
		return rateFrom, deleteAt, nil
	}
	a := quotaObservation{account: r.account, generation: anchor.Generation, at: anchor.At, reset: anchor.Reset, plan: r.plan, used: anchor.Used}
	checkpoints, err := db.adaptiveQuotaReadings(ctx, anchor.At, r.at-1)
	if err != nil {
		return -1, 0, err
	}
	cost, err := db.quotaSampleCost(ctx, a, r, checkpoints)
	if err != nil {
		return -1, 0, err
	}
	if cost > 0 && db.adaptiveQuotaLocal {
		var containsLocal bool
		if err := db.conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_logs
			WHERE inbound_endpoint='codex-local' AND channel='codex'
			  AND COALESCE(quota_plan,'') IN ('','prolite') AND status_code>=200 AND status_code<300
			  AND created_at >= $1 AND created_at < $2)`,
			db.timeArg(time.Unix(a.at, 0)), db.timeArg(time.Unix(r.at, 0))).Scan(&containsLocal); err != nil {
			return -1, 0, err
		}
		if containsLocal {
			cost = 0
		}
	}
	points := r.used - anchor.Used
	if cost <= 0 || math.IsNaN(cost) || math.IsInf(cost, 0) {
		if points > 0 && s.Trial != nil {
			deleteAt, s.Trial = s.Trial.At, nil
		}
		s.Anchor = s.Last
	} else if points > 0 && math.Max(points, cost/s.Confirmed) >= minAdaptiveQuotaMovement {
		if changed, remove := s.evaluateQuotaInterval(cost, points, r.at); changed {
			rateFrom = r.at
		} else {
			deleteAt = remove
		}
		s.Anchor = s.Last
	}
	return rateFrom, deleteAt, nil
}

const adaptiveQuotaRateQuery = `COALESCE((SELECT r.usd_per_percent FROM codex_adaptive_quota_rates r
	WHERE r.account_id=u.account_id AND r.account_id=%d AND r.generation=u.credential_generation
		AND u.quota_plan='prolite' AND r.effective_at<=u.created_at
	ORDER BY r.effective_at DESC LIMIT 1),0)`

func (db *DB) adaptiveQuotaRateSQL() string {
	if db.adaptiveQuotaAccount <= 0 {
		return "CAST(0 AS DOUBLE PRECISION)"
	}
	gateway := fmt.Sprintf(adaptiveQuotaRateQuery, db.adaptiveQuotaAccount)
	if !db.adaptiveQuotaLocal {
		return gateway
	}
	return fmt.Sprintf(`CASE WHEN u.inbound_endpoint='%s' AND COALESCE(u.quota_plan,'') IN ('','prolite')
		THEN COALESCE((SELECT r.usd_per_percent FROM codex_adaptive_quota_rates r
		  WHERE r.account_id=%d AND r.effective_at<=u.created_at
		  ORDER BY r.effective_at DESC, r.generation DESC LIMIT 1),0)
		ELSE %s END`, localusage.Endpoint, db.adaptiveQuotaAccount, gateway)
}

// Repeated whole-percent readings can still hide fractional consumption.
func (db *DB) adaptiveQuotaProjectionAt(ctx context.Context, s adaptiveQuotaState) (time.Time, error) {
	cycleStart := s.Last.Reset - int64(adaptiveQuotaWeek/time.Second)
	var at int64
	err := db.conn.QueryRowContext(ctx, `SELECT COALESCE(MIN(observed_at),$2)
		FROM codex_weekly_quota_observations
		WHERE account_id=$1 AND observed_at>COALESCE((
			SELECT MAX(observed_at) FROM codex_weekly_quota_observations
			WHERE account_id=$1 AND observed_at BETWEEN $3 AND $2
			  AND (generation<>$4 OR plan<>'prolite' OR reset_at NOT BETWEEN $5 AND $6 OR used_percent<>$7)
		),$3-1) AND observed_at BETWEEN $3 AND $2 AND generation=$4 AND plan='prolite'
		  AND reset_at BETWEEN $5 AND $6 AND used_percent=$7`,
		db.adaptiveQuotaAccount, s.Last.At, cycleStart, s.Last.Generation,
		s.Last.Reset-adaptiveResetToleranceSeconds, s.Last.Reset+adaptiveResetToleranceSeconds, s.Last.Used).Scan(&at)
	return time.Unix(at, 0).UTC(), err
}

func (db *DB) adaptiveQuotaTailCost(ctx context.Context, s adaptiveQuotaState, start, now time.Time) (float64, error) {
	var cost float64
	scope := "(u.account_id=$1 AND u.credential_generation=$2 AND u.quota_plan='prolite')"
	if db.adaptiveQuotaLocal {
		scope = fmt.Sprintf("(%s OR (u.inbound_endpoint='%s' AND COALESCE(u.quota_plan,'') IN ('','prolite')))", scope, localusage.Endpoint)
	}
	err := db.conn.QueryRowContext(ctx, `SELECT COALESCE(SUM(u.account_billed),0) FROM usage_logs u
		WHERE `+scope+` AND u.channel='codex'
			AND u.status_code>=200 AND u.status_code<300 AND TRIM(COALESCE(u.internal_reason,''))=''
			AND u.created_at>=$3 AND u.created_at<$4`,
		db.adaptiveQuotaAccount, s.Last.Generation, db.timeArg(start), db.timeArg(now)).Scan(&cost)
	if err != nil || !db.adaptiveQuotaLocal {
		return cost, err
	}
	local, err := db.unpricedLocalQuotaRequests(ctx, start, now, UsageLogFilter{}, "0", true)
	for _, req := range local {
		cost += req.cost
	}
	return cost, err
}

// Only request an upstream read when actual traffic has accumulated behind an old reading.
func (db *DB) AdaptiveCodexQuotaProbeDue(ctx context.Context, now time.Time) (bool, error) {
	if db.adaptiveQuotaAccount <= 0 || db.GetUsageLogMode() != UsageLogModeFull {
		return false, nil
	}
	s, stored, err := db.loadAdaptiveQuota(ctx)
	if err != nil || stored == "" || s.Anchor.At == 0 ||
		now.Unix()-s.Last.At < 30 || now.Unix() >= s.Last.Reset || s.Last.Used >= 100 {
		return false, err
	}
	readings, err := db.adaptiveQuotaReadings(ctx, s.Last.At, now.Unix())
	if err != nil {
		return false, err
	}
	if len(readings) > 0 {
		r := readings[len(readings)-1]
		if r.plan != adaptiveQuotaPlan || now.Unix()-r.at < 30 || r.used >= 100 || r.reset <= now.Unix() {
			return false, nil
		}
		s.Last = adaptiveQuotaReading{r.at, r.reset, r.generation, r.used}
	}
	cost, err := db.adaptiveQuotaTailCost(ctx, s, time.Unix(s.Last.At, 0), now)
	threshold := 4.0
	if db.adaptiveQuotaLocal {
		// Sample active shared traffic before a whole point is spent so the
		// last-old / first-new bracket is narrower than the regular poll.
		if now.Unix()-s.Last.At >= 120 && cost > 0 {
			return true, err
		}
		threshold = 0.25
	}
	return err == nil && cost/s.rate() >= threshold, err
}

func (db *DB) adaptiveQuotaStatus(ctx context.Context, s adaptiveQuotaState, now time.Time) (*AdaptiveQuotaStatus, error) {
	if s.Last.Reset <= now.Unix() {
		return nil, nil
	}
	observedAt := time.Unix(s.Last.At, 0).UTC()
	status := &AdaptiveQuotaStatus{
		projectionAt: observedAt,
		Phase:        "baseline", USDPerPercent: s.rate(), ObservedPercent: s.Last.Used,
		ObservedAt: observedAt, ResetsAt: time.Unix(s.Last.Reset, 0).UTC(),
	}
	if s.Trial != nil {
		status.Phase = "provisional"
	} else if s.Calibrated {
		status.Phase = "confirmed"
	} else if s.CycleSeeded {
		status.Phase = "cycle"
	}
	if db.GetUsageLogMode() == UsageLogModeFull && s.Anchor.At > 0 && s.rate() > 0 {
		anchor, err := db.adaptiveQuotaProjectionAt(ctx, s)
		if err != nil {
			return nil, err
		}
		status.projectionAt = anchor
		cost, err := db.adaptiveQuotaTailCost(ctx, s, anchor, now)
		if err != nil {
			return nil, err
		}
		estimated := min(100, s.Last.Used+cost/s.rate())
		status.EstimatedUsed = &estimated
	}
	return status, nil
}
