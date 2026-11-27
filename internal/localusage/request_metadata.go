package localusage

// RequestMetadata is optional allowlisted telemetry. IDs must be locally
// generated one-way pseudonyms. Neither raw chat, filenames, identities, paths,
// endpoints, account IDs, error text nor tool arguments belong in this object.
// Pointer fields distinguish unavailable metadata from a reported zero/false.
type RequestMetadata struct {
	SessionID                string `json:"session_id,omitempty"`
	TurnID                   string `json:"turn_id,omitempty"`
	RequestID                string `json:"request_id,omitempty"`
	ThreadID                 string `json:"thread_id,omitempty"`
	ResponseID               string `json:"response_id,omitempty"`
	AttemptNumber            *int64 `json:"attempt_number,omitempty"`
	SamplingKind             string `json:"sampling_kind,omitempty"`
	Client                   string `json:"client,omitempty"`
	ReasoningEffort          string `json:"reasoning_effort,omitempty"`
	EffectiveReasoningEffort string `json:"effective_reasoning_effort,omitempty"`
	Speed                    string `json:"speed,omitempty"`
	RequestedSpeed           string `json:"requested_speed,omitempty"`
	DurationMs               *int64 `json:"duration_ms,omitempty"`
	FirstTokenMs             *int64 `json:"first_token_ms,omitempty"`
	ContextWindowTokens      *int64 `json:"context_window_tokens,omitempty"`
	IsSubagent               *bool  `json:"is_subagent,omitempty"`
	Stream                   *bool  `json:"stream,omitempty"`
	ViaWebsocket             *bool  `json:"via_websocket,omitempty"`
}

func known(s string, choices ...string) string {
	for _, v := range choices {
		if s == v {
			return s
		}
	}
	return ""
}

func pseudonymous(s string) string {
	if poolSlug.MatchString(s) {
		return s
	}
	return ""
}

func bounded(n *int64, min, max int64) *int64 {
	if n != nil && *n >= min && *n <= max {
		return n
	}
	return nil
}

// Sanitized drops unrecognized optional fields individually instead of losing
// the usable token totals for the request (or the rest of a queued batch).
func (m *RequestMetadata) Sanitized() *RequestMetadata {
	if m == nil {
		return nil
	}
	r := RequestMetadata{
		SessionID: pseudonymous(m.SessionID), TurnID: pseudonymous(m.TurnID), RequestID: pseudonymous(m.RequestID),
		ThreadID: pseudonymous(m.ThreadID), ResponseID: pseudonymous(m.ResponseID),
		AttemptNumber:            bounded(m.AttemptNumber, 1, 1_000_000),
		SamplingKind:             known(m.SamplingKind, "sampling", "foreground_compaction", "background_compaction"),
		Client:                   known(m.Client, "cli", "desktop", "ide", "exec"),
		ReasoningEffort:          known(m.ReasoningEffort, "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "persistent"),
		EffectiveReasoningEffort: known(m.EffectiveReasoningEffort, "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "persistent"),
		Speed:                    known(m.Speed, "standard", "fast", "ultrafast"),
		RequestedSpeed:           known(m.RequestedSpeed, "standard", "fast", "ultrafast"),
		DurationMs:               bounded(m.DurationMs, 1, 86_400_000), FirstTokenMs: bounded(m.FirstTokenMs, 1, 86_400_000),
		ContextWindowTokens: bounded(m.ContextWindowTokens, 1, 100_000_000),
		IsSubagent:          m.IsSubagent, Stream: m.Stream, ViaWebsocket: m.ViaWebsocket,
	}
	if r.FirstTokenMs != nil && r.DurationMs != nil && *r.FirstTokenMs > *r.DurationMs {
		r.FirstTokenMs = nil
	}
	if r == (RequestMetadata{}) {
		return nil
	}
	return &r
}
