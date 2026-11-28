package main

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/codex2api/internal/localusage"
	"github.com/google/uuid"
)

const (
	rolloutHeadLimit = 256 << 10
	rolloutTailLimit = 512 << 10
)

var upstreamIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

type modelHook struct {
	Event          string             `json:"hook_event_name"`
	Status         string             `json:"status"`
	Model          string             `json:"model"`
	Usage          *localusage.Tokens `json:"token_usage"`
	SessionID      string             `json:"session_id"`
	TurnID         string             `json:"turn_id"`
	ThreadID       string             `json:"thread_id"`
	RequestID      string             `json:"request_id"`
	ResponseID     string             `json:"response_id"`
	AttemptNumber  *int64             `json:"attempt_number"`
	SamplingKind   string             `json:"kind"`
	AgentID        string             `json:"agent_id"`
	TranscriptPath string             `json:"transcript_path"`
}

func (h modelHook) metadata(codexHome, key, clientOverride string) *localusage.RequestMetadata {
	m := localusage.RequestMetadata{
		SessionID:  pseudonym(key, "session", "", h.SessionID),
		TurnID:     pseudonym(key, "turn", h.SessionID, h.TurnID),
		ThreadID:   pseudonym(key, "thread", h.SessionID, h.ThreadID),
		RequestID:  pseudonym(key, "request", h.SessionID, h.RequestID),
		ResponseID: pseudonym(key, "response", h.SessionID, h.ResponseID),
		Client:     allowedClient(clientOverride),
	}
	if h.AttemptNumber != nil && *h.AttemptNumber > 0 && *h.AttemptNumber <= 1_000_000 && m.RequestID != "" {
		m.AttemptNumber = h.AttemptNumber
	}
	switch h.SamplingKind {
	case "sampling", "foreground_compaction", "background_compaction":
		m.SamplingKind = h.SamplingKind
	}
	if upstreamIdentifier.MatchString(h.AgentID) {
		v := true
		m.IsSubagent = &v
	}
	if f, session := h.openRollout(codexHome); f != nil {
		defer f.Close()
		if m.Client == "" {
			m.Client = session.client()
		}
		if m.IsSubagent == nil {
			switch session.ThreadSource {
			case "subagent":
				v := true
				m.IsSubagent = &v
			case "user":
				v := false
				m.IsSubagent = &v
			}
		}
		// This is the configured effort of the exact turn and model, not a
		// claim about how long the provider reasoned. Compaction requests may
		// have their own configuration, so only sampling is eligible.
		if h.SamplingKind == "" || h.SamplingKind == "sampling" {
			m.ReasoningEffort = h.rolloutEffort(f)
		}
	}
	if m.SessionID == "" && m.TurnID == "" && m.ThreadID == "" &&
		m.RequestID == "" && m.ResponseID == "" && m.Client == "" &&
		m.ReasoningEffort == "" && m.IsSubagent == nil && m.SamplingKind == "" {
		return nil
	}
	return &m
}

// A keyed, domain-separated pseudonym prevents the receiver from learning raw
// upstream IDs. IDs are comparable only while the same dedicated token is used.
func pseudonym(key, domain, scope, id string) string {
	if !upstreamIdentifier.MatchString(id) {
		return ""
	}
	if scope != "" && !upstreamIdentifier.MatchString(scope) {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = io.WriteString(mac, "codex2api/usage/v2\x00"+domain+"\x00"+scope+"\x00"+id)
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func allowedClient(v string) string {
	switch v {
	case "cli", "desktop", "ide", "exec":
		return v
	default:
		return ""
	}
}

type rolloutHeader struct {
	ID           string          `json:"id"`
	SessionID    string          `json:"session_id"`
	Originator   string          `json:"originator"`
	Source       json.RawMessage `json:"source"`
	ThreadSource string          `json:"thread_source"`
}

func (s rolloutHeader) client() string {
	// Session creation metadata is not proof of the client that resumed it.
	// Know only these enum/literal pairs; do not send arbitrary origin strings.
	var source string
	_ = json.Unmarshal(s.Source, &source)
	switch source {
	case "cli":
		return "cli"
	case "exec":
		return "exec"
	case "vscode":
		switch s.Originator {
		case "Codex Desktop", "codex_work_desktop":
			return "desktop"
		case "codex_vscode", "codex-vscode":
			return "ide"
		}
	case "mcp":
		if s.Originator == "Codex Desktop" {
			return "desktop"
		}
	}
	return ""
}

func rolloutMatchesThread(name, thread string) bool {
	const timestampLayout = "2006-01-02T15-04-05"
	stem, hasPrefix := strings.CutPrefix(name, "rollout-")
	stem, hasExtension := strings.CutSuffix(stem, ".jsonl")
	if !hasPrefix || !hasExtension || len(stem) <= len(timestampLayout) || stem[len(timestampLayout)] != '-' {
		return false
	}
	if _, err := time.Parse(timestampLayout, stem[:len(timestampLayout)]); err != nil {
		return false
	}
	ids := stem[len(timestampLayout)+1:]
	if ids == thread {
		return true
	}
	// A revert keeps the thread ID and assigns its new file a distinct rollout ID.
	rolloutID, sameThread := strings.CutPrefix(ids, thread+"_")
	id, err := uuid.Parse(rolloutID)
	return sameThread && err == nil && id.String() == rolloutID
}

func (h modelHook) openRollout(home string) (*os.File, rolloutHeader) {
	var empty rolloutHeader
	thread := h.ThreadID
	if thread == "" {
		thread = h.SessionID
	}
	if home == "" || !upstreamIdentifier.MatchString(h.SessionID) ||
		!upstreamIdentifier.MatchString(thread) || !filepath.IsAbs(normalizeRolloutPath(h.TranscriptPath)) {
		return nil, empty
	}
	base := filepath.Join(home, "sessions")
	rel, err := filepath.Rel(normalizeRolloutPath(base), normalizeRolloutPath(h.TranscriptPath))
	if err != nil || !filepath.IsLocal(rel) {
		return nil, empty
	}
	name := filepath.Base(rel)
	if !rolloutMatchesThread(name, thread) {
		return nil, empty
	}
	if dir, err := os.Lstat(base); err != nil || !dir.IsDir() {
		return nil, empty
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, empty
	}
	defer root.Close()
	s, err := root.Lstat(rel)
	if err != nil || !s.Mode().IsRegular() {
		return nil, empty
	}
	f, err := openRolloutFile(root, rel)
	if err != nil {
		return nil, empty
	}
	fail := func() (*os.File, rolloutHeader) {
		_ = f.Close()
		return nil, empty
	}
	current, err := f.Stat()
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(s, current) {
		return fail()
	}
	// The first committed record must be session_meta and match the exact
	// emitting thread and session. Unknown or missing metadata is harmless.
	b := bufio.NewReaderSize(f, rolloutHeadLimit)
	line, err := b.ReadSlice('\n')
	if err != nil || !json.Valid(line) {
		return fail()
	}
	var row struct {
		Type    string        `json:"type"`
		Payload rolloutHeader `json:"payload"`
	}
	if json.Unmarshal(line, &row) != nil || row.Type != "session_meta" || row.Payload.ID != thread {
		return fail()
	}
	if row.Payload.SessionID != h.SessionID && !(row.Payload.SessionID == "" && thread == h.SessionID) {
		return fail()
	}
	return f, row.Payload
}

func (h modelHook) rolloutEffort(f *os.File) string {
	if !upstreamIdentifier.MatchString(h.TurnID) {
		return ""
	}
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	start := max(int64(0), info.Size()-rolloutTailLimit)
	data := make([]byte, info.Size()-start)
	n, err := f.ReadAt(data, start)
	if err != nil && err != io.EOF {
		return ""
	}
	data = data[:n]
	if start != 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return ""
		}
		data = data[i+1:]
	}
	// Ignore a partially appended last line. Decode only typed turn_context
	// records, never prompt/response/tool content into fields or outputs.
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 {
		return ""
	}
	data = data[:i]
	for len(data) > 0 {
		i = bytes.LastIndexByte(data, '\n')
		line := data[i+1:]
		if i < 0 {
			data = nil
		} else {
			data = data[:i]
		}
		if !bytes.Contains(line, []byte(`"turn_context"`)) || len(line) > rolloutHeadLimit {
			continue
		}
		var context struct {
			Type    string `json:"type"`
			Payload struct {
				TurnID string `json:"turn_id"`
				Model  string `json:"model"`
				Effort string `json:"effort"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &context) != nil || context.Type != "turn_context" ||
			context.Payload.TurnID != h.TurnID {
			continue
		}
		if context.Payload.Model != h.Model {
			return ""
		}
		switch context.Payload.Effort {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "persistent":
			return context.Payload.Effort
		default:
			return ""
		}
	}
	return ""
}
