// Package localusage defines the wire format for direct Codex usage reports.
package localusage

import (
	"encoding/hex"
	"math"
	"regexp"
	"time"
)

const (
	Path                 = "/api/codex-usage/reports"
	Endpoint             = "codex-local"
	SecretEnv            = "CODEX_LOCAL_USAGE_TOKEN"
	MaxBatch             = 32
	MaxConversationBytes = 8 << 20
	// JSON encodes the two byte slices as base64. Reserve room for usage fields.
	MaxBody = 2*((MaxConversationBytes+2)/3*4) + 64<<10
)

type Tokens struct {
	Input      int64  `json:"input_tokens"`
	Cached     int64  `json:"cached_input_tokens"`
	CacheWrite *int64 `json:"cache_write_input_tokens,omitempty"`
	Output     int64  `json:"output_tokens"`
	Reasoning  int64  `json:"reasoning_output_tokens"`
	Total      int64  `json:"total_tokens"`
}

// SanitizedCacheWrite leaves the core usage counters valid when an
// unrecognized optional cache-write count is received.
func (t Tokens) SanitizedCacheWrite() *int64 {
	return bounded(t.CacheWrite, 0, 2_147_483_647)
}

type Event struct {
	ID              string           `json:"id"`
	CreatedAt       time.Time        `json:"created_at"`
	Model           string           `json:"model"`
	Tokens          Tokens           `json:"tokens"`
	ToolCall        bool             `json:"tool_call,omitempty"`
	WeeklyQuota     *WeeklyQuota     `json:"weekly_quota,omitempty"`
	QuotaPoolID     string           `json:"quota_pool_id,omitempty"`
	RequestMetadata *RequestMetadata `json:"request_metadata,omitempty"`
	Conversation    *Conversation    `json:"conversation,omitempty"`
}

type Conversation struct {
	Request   []byte `json:"request,omitempty"`
	Response  []byte `json:"response,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (c *Conversation) Valid() bool {
	return c == nil || (len(c.Request)+len(c.Response) > 0 &&
		len(c.Request) <= MaxConversationBytes && len(c.Response) <= MaxConversationBytes)
}

// WeeklyQuota is optional metadata from an officially observed Codex weekly
// snapshot matched to this request. PoolID is a locally chosen pseudonym shared
// only by clients on the same subscription/limit, not an account identifier.
type WeeklyQuota struct {
	PoolID        string    `json:"pool_id"`
	LimitID       string    `json:"limit_id"`
	PlanType      string    `json:"plan_type"`
	WindowMinutes int       `json:"window_minutes"`
	UsedPercent   *float64  `json:"used_percent"`
	ResetsAt      int64     `json:"resets_at"`
	ObservedAt    time.Time `json:"observed_at"`
	// Set only when the client proves this snapshot is request-correlated.
	// Independently observed rate gauges can remain informative but cannot
	// be treated as measured spending by this particular model request.
	CalibrationEligible bool `json:"calibration_eligible,omitempty"`
}

var poolSlug = regexp.MustCompile(`^[a-f0-9]{32}$`)
var planSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// Valid forbids rolling five-hour limits, non-Codex meters, stale snapshots and
// attaching a snapshot across a quota cycle. Absent optional metadata is valid.
func (q *WeeklyQuota) Valid(created time.Time) bool {
	if q == nil {
		return true
	}
	offset := q.ObservedAt.Sub(created)
	return q.validGauge() && offset >= -10*time.Second && offset <= 10*time.Second
}

func (q WeeklyQuota) validGauge() bool {
	if !poolSlug.MatchString(q.PoolID) || !planSlug.MatchString(q.PlanType) ||
		q.LimitID != "codex" || q.WindowMinutes != 7*24*60 || q.UsedPercent == nil || q.ObservedAt.IsZero() {
		return false
	}
	used := *q.UsedPercent
	reset := time.Unix(q.ResetsAt, 0)
	return !math.IsNaN(used) && !math.IsInf(used, 0) && used >= 0 && used <= 100 &&
		reset.After(q.ObservedAt) && !reset.After(q.ObservedAt.Add(7*24*time.Hour+time.Minute))
}

// ValidQuotaPool ensures accounting uses a configured pseudonym, not a
// subscription identifier. Both shapes must agree when a snapshot is supplied.
func (e Event) ValidQuotaPool() string {
	if poolSlug.MatchString(e.QuotaPoolID) {
		return e.QuotaPoolID
	}
	return ""
}

type Batch struct {
	Events       []Event       `json:"events,omitempty"`
	QuotaSamples []QuotaSample `json:"quota_samples,omitempty"`
}

// QuotaSample is an independent official account/rateLimits/read observation.
// CaptureComplete is an explicit operator assertion: all clients/surfaces
// consuming this exact pool are tracked. It is never true by default.
type QuotaSample struct {
	PoolID          string    `json:"pool_id"`
	LimitID         string    `json:"limit_id"`
	PlanType        string    `json:"plan_type"`
	WindowMinutes   int       `json:"window_minutes"`
	UsedPercent     *float64  `json:"used_percent"`
	ResetsAt        int64     `json:"resets_at"`
	ObservedAt      time.Time `json:"observed_at"`
	CaptureComplete bool      `json:"capture_complete,omitempty"`
}

func (q QuotaSample) Valid(now time.Time) bool {
	gauge := WeeklyQuota{PoolID: q.PoolID, LimitID: q.LimitID, PlanType: q.PlanType,
		WindowMinutes: q.WindowMinutes, UsedPercent: q.UsedPercent, ResetsAt: q.ResetsAt, ObservedAt: q.ObservedAt}
	return gauge.validGauge() && !q.ObservedAt.After(now.Add(10*time.Minute)) && !q.ObservedAt.Before(now.Add(-35*24*time.Hour))
}

var modelSlug = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,99}$`)

func (e Event) Valid(now time.Time) bool {
	if len(e.ID) != 32 {
		return false
	}
	if _, err := hex.DecodeString(e.ID); err != nil {
		return false
	}
	if !modelSlug.MatchString(e.Model) || e.CreatedAt.IsZero() || e.CreatedAt.After(now.Add(10*time.Minute)) {
		return false
	}
	t := e.Tokens
	return t.Input >= 0 && t.Cached >= 0 && t.Cached <= t.Input &&
		t.Output >= 0 && t.Reasoning >= 0 && t.Reasoning <= t.Output &&
		t.Total > 0 && t.Total <= 2_147_483_647 &&
		t.Input <= t.Total && t.Output <= t.Total
}
