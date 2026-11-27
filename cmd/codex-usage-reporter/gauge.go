package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/codex2api/internal/localusage"
)

const weeklyMinutes = 7 * 24 * 60
const maxPendingGaugeBatch = 8
const maxRPCLine = 1 << 20

var gaugePlanSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

type quotaWindow struct {
	UsedPercent    *float64 `json:"usedPercent"`
	WindowMinutes  *int     `json:"windowDurationMins"`
	ResetTimestamp *int64   `json:"resetsAt"`
}

type quotaRateLimit struct {
	LimitID   string       `json:"limitId"`
	PlanType  string       `json:"planType"`
	Primary   *quotaWindow `json:"primary"`
	Secondary *quotaWindow `json:"secondary"`
}

func parseQuotaResult(raw json.RawMessage, poolID string, observed time.Time) (localusage.QuotaSample, error) {
	var result struct {
		RateLimits quotaRateLimit            `json:"rateLimits"`
		Buckets    map[string]quotaRateLimit `json:"rateLimitsByLimitId"`
	}
	var empty localusage.QuotaSample
	if json.Unmarshal(raw, &result) != nil {
		return empty, errors.New("could not decode official Codex quota result")
	}
	rate := result.RateLimits
	if named, ok := result.Buckets["codex"]; ok {
		rate = named
	}
	if rate.LimitID != "codex" || !gaugePlanSlug.MatchString(rate.PlanType) {
		return empty, errors.New("the installed Codex did not return an identifiable Codex subscription limit")
	}
	var selected *quotaWindow
	for _, w := range []*quotaWindow{rate.Primary, rate.Secondary} {
		if w == nil || w.WindowMinutes == nil || *w.WindowMinutes != weeklyMinutes {
			continue
		}
		if selected != nil {
			return empty, errors.New("multiple weekly quota windows are ambiguous")
		}
		selected = w
	}
	if selected == nil || selected.UsedPercent == nil || selected.ResetTimestamp == nil {
		return empty, errors.New("official Codex usage has no complete weekly window")
	}
	used := *selected.UsedPercent
	reset := time.Unix(*selected.ResetTimestamp, 0)
	if math.IsNaN(used) || math.IsInf(used, 0) || used < 0 || used > 100 ||
		!reset.After(observed) || reset.After(observed.Add(7*24*time.Hour+time.Minute)) {
		return empty, errors.New("official Codex usage returned an invalid weekly window")
	}
	sample := localusage.QuotaSample{
		PoolID: poolID, LimitID: "codex", PlanType: rate.PlanType,
		WindowMinutes: weeklyMinutes, UsedPercent: selected.UsedPercent,
		ResetsAt: *selected.ResetTimestamp, ObservedAt: observed.UTC(),
	}
	if !sample.Valid(observed) {
		return empty, errors.New("official weekly observation failed protocol validation")
	}
	return sample, nil
}

func validCLIPath(p string) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	switch strings.ToLower(filepath.Base(p)) {
	case "codex", "codex.exe":
		info, err := os.Stat(p)
		return err == nil && info.Mode().IsRegular()
	default:
		return false
	}
}

func officialGauge(parent context.Context, path, poolID string) (localusage.QuotaSample, error) {
	var empty localusage.QuotaSample
	if !validCLIPath(path) {
		return empty, errors.New("quota_codex_path must be an absolute path to the installed Codex executable")
	}
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "app-server")
	cmd.Dir = os.TempDir()
	cmd.WaitDelay = 750 * time.Millisecond
	cmd.Stderr = io.Discard // Never relay diagnostics, credentials, or server prose.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return empty, errors.New("could not start official Codex quota reader")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return empty, errors.New("could not start official Codex quota reader")
	}
	if err := cmd.Start(); err != nil {
		return empty, errors.New("could not start official Codex quota reader")
	}
	defer func() {
		_ = stdin.Close()
		cancel()
		_ = cmd.Wait()
	}()
	return officialGaugeRPC(stdin, stdout, poolID, time.Now)
}

func officialGaugeRPC(in io.Writer, out io.Reader, poolID string, now func() time.Time) (localusage.QuotaSample, error) {
	var empty localusage.QuotaSample
	reader := bufio.NewScanner(out)
	reader.Buffer(make([]byte, 16<<10), maxRPCLine)
	writer := json.NewEncoder(in)
	send := func(v any) error {
		if writer.Encode(v) != nil {
			return errors.New("could not request official Codex quota")
		}
		return nil
	}
	receive := func(id int) (json.RawMessage, error) {
		for n := 0; n < 64 && reader.Scan(); n++ {
			var msg struct {
				ID     *int            `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if json.Unmarshal(reader.Bytes(), &msg) != nil || msg.ID == nil || *msg.ID != id {
				continue
			}
			if len(msg.Error) != 0 && string(msg.Error) != "null" {
				return nil, errors.New("the installed Codex could not read its subscription quota")
			}
			if len(msg.Result) == 0 || string(msg.Result) == "null" {
				break
			}
			return msg.Result, nil
		}
		return nil, errors.New("official Codex quota response unavailable")
	}
	if err := send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"clientInfo": map[string]string{"name": "codex2api-weekly-gauge", "version": "0.2.0"}},
	}); err != nil {
		return empty, err
	}
	if _, err := receive(1); err != nil {
		return empty, err
	}
	if err := send(map[string]string{"jsonrpc": "2.0", "method": "initialized"}); err != nil {
		return empty, err
	}
	if err := send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "account/rateLimits/read"}); err != nil {
		return empty, err
	}
	raw, err := receive(2)
	if err != nil {
		return empty, err
	}
	return parseQuotaResult(raw, poolID, now())
}

func sampleQuota(folder string, cfg settings) error {
	if cfg.QuotaPoolID == "" || cfg.QuotaCodexPath == "" {
		return errors.New("quota sampling needs an explicit quota_pool_id and quota_codex_path")
	}
	sample, err := officialGauge(context.Background(), cfg.QuotaCodexPath, cfg.QuotaPoolID)
	if err != nil {
		// Existing queued gauges can still be retried when the provider's
		// official status reader is temporarily unavailable.
		return errors.Join(err, flush(folder, cfg, ""))
	}
	// The observation does not claim complete pool coverage. That requires an
	// explicit, separately verified operator attestation; do not infer it.
	raw, _ := json.Marshal(sample)
	digest := sha256.Sum256(raw)
	name := hex.EncodeToString(digest[:16]) + ".json"
	if err := enqueueObserved(quotaQueue(folder), name, sample); err != nil {
		return err
	}
	return flush(folder, cfg, "")
}

func quotaQueue(events string) string {
	return filepath.Join(filepath.Dir(events), "quota-pending")
}
