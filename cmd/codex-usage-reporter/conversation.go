package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/codex2api/internal/localusage"
	"github.com/codex2api/internal/toolcall"
)

const maxRolloutSlice = 3 * localusage.MaxConversationBytes

type conversationCheckpoint struct {
	Offset int64
	Tail   [32]byte
	At     time.Time
}

func (h modelHook) checkpointFile(data, token string) string {
	id := pseudonym(token, "model-call", h.SessionID, h.TurnID)
	if id == "" || !upstreamIdentifier.MatchString(h.SessionID) {
		return ""
	}
	return filepath.Join(data, "conversation-checkpoints", id+".json")
}

func rolloutBoundary(f *os.File, end int64) ([32]byte, bool) {
	var empty [32]byte
	if end <= 0 {
		return empty, false
	}
	tail := make([]byte, min(end, 128))
	if _, err := f.ReadAt(tail, end-int64(len(tail))); err != nil || tail[len(tail)-1] != '\n' {
		return empty, false
	}
	return sha256.Sum256(tail), true
}

func (h modelHook) markConversationStart(home, file string) {
	if file == "" {
		return
	}
	_ = os.Remove(file)
	f, _ := h.openRollout(home)
	if f == nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	if tail, ok := rolloutBoundary(f, info.Size()); ok {
		_ = enqueueObserved(filepath.Dir(file), filepath.Base(file),
			conversationCheckpoint{Offset: info.Size(), Tail: tail, At: time.Now()})
	}
}

type conversationRolloutRow struct {
	Type    string `json:"type"`
	Payload struct {
		Type       string             `json:"type"`
		Role       string             `json:"role"`
		Phase      string             `json:"phase"`
		TurnID     string             `json:"turn_id"`
		SessionID  string             `json:"session_id"`
		ThreadID   string             `json:"thread_id"`
		ResponseID string             `json:"response_id"`
		Usage      *localusage.Tokens `json:"usage"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Item struct {
			Moderation struct {
				Display struct {
					Mode string `json:"mode"`
				} `json:"display"`
			} `json:"moderation"`
			Text    string `json:"text"`
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"item"`
	} `json:"payload"`
}

type conversationPart struct {
	items     []json.RawMessage
	size      int
	truncated bool
}

func (p *conversationPart) append(item json.RawMessage) {
	if p.size+len(item)+1 > localusage.MaxConversationBytes-32 {
		p.truncated = true
		return
	}
	p.items = append(p.items, item)
	p.size += len(item) + 1
}

func (p *conversationPart) json(key string) []byte {
	if len(p.items) == 0 {
		return nil
	}
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(map[string][]json.RawMessage{key: p.items})
	return body.Bytes()
}

func rolloutSlice(f *os.File, start, end int64) ([]byte, bool) {
	if start < 0 || end < start || end-start > maxRolloutSlice {
		return nil, false
	}
	data := make([]byte, end-start)
	n, err := f.ReadAt(data, start)
	if n != len(data) || err != nil && err != io.EOF {
		return nil, false
	}
	return data, true
}

func walkRollout(data []byte, parse func(conversationRolloutRow, []byte)) {
	for len(data) > 0 {
		line, rest, ok := bytes.Cut(data, []byte{'\n'})
		if !ok {
			break
		}
		data = rest
		var row conversationRolloutRow
		if json.Unmarshal(line, &row) == nil {
			parse(row, line)
		}
	}
}

func (h modelHook) currentConversation(home, file string) (*localusage.Conversation, bool) {
	if h.Status != "completed" || h.Usage == nil ||
		(h.SamplingKind != "" && h.SamplingKind != "sampling") {
		return nil, false
	}
	f, header := h.openRollout(home)
	if f == nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false
	}
	if file != "" {
		raw, err := os.ReadFile(file)
		if err == nil {
			_ = os.Remove(file)
			var checkpoint conversationCheckpoint
			if json.Unmarshal(raw, &checkpoint) == nil && time.Since(checkpoint.At) <= 45*time.Minute {
				if tail, ok := rolloutBoundary(f, checkpoint.Offset); ok && tail == checkpoint.Tail {
					body, toolCall := h.conversationFromCheckpoint(f, header.ID, checkpoint.Offset, info.Size())
					if body != nil && len(body.Response) > 0 || toolCall {
						return body, toolCall
					}
					if recovered := h.conversationFromResponseID(f, header.ID, info.Size()); recovered != nil {
						return recovered, false
					}
					return body, false
				}
			}
		}
	}
	return h.conversationFromResponseID(f, header.ID, info.Size()), false
}

func (h modelHook) conversationFromCheckpoint(f *os.File, thread string, start, end int64) (*localusage.Conversation, bool) {
	after, ok := rolloutSlice(f, start, end)
	if !ok {
		return nil, false
	}

	var response conversationPart
	var toolCall bool
	usageCount, matches, otherTurn := 0, false, false
	walkRollout(after, func(row conversationRolloutRow, data []byte) {
		p := row.Payload
		if p.TurnID != "" && p.TurnID != h.TurnID {
			otherTurn = true
		}
		if row.Type == "token_usage_record" {
			usageCount++
			matches = h.matchesUsage(row, thread)
		}
		if row.Type == "response_item" && usageCount == 0 {
			isTool := toolcall.IsResponseItem(p.Type)
			toolCall = toolCall || isTool
			if (p.Type == "message" && p.Role == "assistant") || p.Type == "function_call" || p.Type == "custom_tool_call" {
				response.append(rolloutPayload(data))
			}
		}
	})
	if otherTurn {
		return nil, false
	}
	if usageCount == 0 {
		// Some Desktop builds persist token usage only after this hook returns.
		return h.conversationBeforeUsage(f, start, after)
	}
	if usageCount != 1 || !matches {
		return nil, false
	}
	request := h.conversationInput(f, start)
	body := &localusage.Conversation{
		Request: request.json("input"), Response: response.json("output"),
		Truncated: request.truncated || response.truncated,
	}
	if !body.Valid() {
		return nil, toolCall
	}
	return body, toolCall
}

// A live, verified Pre checkpoint bounds this request. Before its usage is
// persisted, accept only visible assistant messages independently confirmed
// by matching same-turn AgentMessage events. Never include tool arguments.
func (h modelHook) conversationBeforeUsage(f *os.File, start int64, data []byte) (*localusage.Conversation, bool) {
	if !upstreamIdentifier.MatchString(h.ResponseID) {
		return nil, false
	}
	var messages, confirmations, phases []string
	var toolCall, invalid bool
	walkRollout(data, func(row conversationRolloutRow, _ []byte) {
		p := row.Payload
		switch {
		case p.TurnID != "" && p.TurnID != h.TurnID:
			invalid = true
		case row.Type == "event_msg" && (p.Type == "task_started" || p.Type == "task_complete" || p.Type == "turn_aborted"):
			invalid = true
		case row.Type == "event_msg" && p.Type == "item_completed" && p.Item.Type == "AgentMessage" && p.TurnID == h.TurnID:
			if p.ThreadID != "" && h.ThreadID != "" && p.ThreadID != h.ThreadID {
				invalid = true
			}
			if mode := p.Item.Moderation.Display.Mode; mode != "" && mode != "show" {
				invalid = true
			}
			text := p.Item.Text
			if text == "" {
				for _, c := range p.Item.Content {
					if c.Type == "Text" || c.Type == "text" {
						text += c.Text
					}
				}
			}
			if text != "" {
				confirmations = append(confirmations, text)
			}
		case row.Type == "response_item" && p.Type == "message" && p.Role == "assistant":
			var text string
			for _, c := range p.Content {
				if c.Type == "output_text" {
					text += c.Text
				}
			}
			if text != "" {
				messages = append(messages, text)
				phases = append(phases, p.Phase)
			}
		case row.Type == "response_item" && toolcall.IsResponseItem(p.Type):
			toolCall = true
		}
	})
	if invalid || len(messages) != len(confirmations) {
		return nil, false
	}
	var response conversationPart
	for i, text := range messages {
		if text != confirmations[i] {
			return nil, false
		}
		msg, _ := json.Marshal(map[string]any{"type": "message", "role": "assistant", "phase": phases[i],
			"content": []map[string]string{{"type": "output_text", "text": text}}})
		response.append(msg)
	}
	request := h.conversationInputFiltered(f, start, false)
	body := &localusage.Conversation{Request: request.json("input"), Response: response.json("output"),
		Truncated: request.truncated || response.truncated}
	if !body.Valid() {
		return nil, toolCall
	}
	return body, toolCall
}

// Some Desktop versions supply PostModelRequest with an exact response ID
// without a usable pre-request checkpoint. Accept only one final assistant
// item in the uniquely matched latest completed response. Tool-only windows
// still require a checkpoint to bind their items to the request.
func (h modelHook) conversationFromResponseID(f *os.File, thread string, end int64) *localusage.Conversation {
	if !upstreamIdentifier.MatchString(h.ResponseID) {
		return nil
	}
	start := max(0, end-maxRolloutSlice)
	data, ok := rolloutSlice(f, start, end)
	if !ok {
		return nil
	}
	if start > 0 {
		first, rest, ok := bytes.Cut(data, []byte{'\n'})
		if !ok {
			return nil
		}
		start += int64(len(first) + 1)
		data = rest
	}
	var candidate, matched json.RawMessage
	var inputEnd, matchedInputEnd int64
	var response conversationPart
	anchored, ambiguous := false, false
	matches := 0
	offset := start
	for len(data) > 0 {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		if !complete {
			break
		}
		lineStart := offset
		offset += int64(len(line) + 1)
		data = rest
		var row conversationRolloutRow
		if json.Unmarshal(line, &row) != nil {
			candidate, anchored = nil, false
			continue
		}
		p := row.Payload
		switch {
		case row.Type == "token_usage_record":
			matched = nil
			if h.matchesUsage(row, thread) {
				matches++
				if anchored && !ambiguous {
					matched, matchedInputEnd = candidate, inputEnd
				}
			}
			anchored = p.TurnID == h.TurnID && p.SessionID == h.SessionID && p.ThreadID == thread
			candidate, ambiguous = nil, false
		case row.Type == "event_msg" && p.Type == "task_started":
			matched, candidate, ambiguous = nil, nil, false
			anchored = p.TurnID == h.TurnID
		case p.TurnID != "" && p.TurnID != h.TurnID:
			matched, candidate, anchored = nil, nil, false
		case row.Type == "response_item" && p.Type == "message" && p.Role == "assistant":
			ambiguous = ambiguous || candidate != nil
			if p.Phase == "" || p.Phase == "final_answer" {
				candidate = rolloutPayload(line)
				inputEnd = lineStart
			} else {
				ambiguous = true
			}
		case row.Type == "response_item" && toolcall.IsResponseItem(p.Type):
			ambiguous = true
		}
	}
	if matches != 1 || len(matched) == 0 {
		return nil
	}
	response.append(matched)
	request := h.conversationInput(f, matchedInputEnd)
	body := &localusage.Conversation{
		Request: request.json("input"), Response: response.json("output"),
		Truncated: request.truncated || response.truncated,
	}
	if !body.Valid() {
		return nil
	}
	return body
}

func (h modelHook) matchesUsage(row conversationRolloutRow, thread string) bool {
	p := row.Payload
	if p.TurnID != h.TurnID || p.SessionID != h.SessionID || p.ThreadID != thread ||
		(h.ResponseID != "" && h.ResponseID != p.ResponseID) || p.Usage == nil {
		return false
	}
	a, b := p.Usage, h.Usage
	return a.Input == b.Input && a.Output == b.Output && a.Cached == b.Cached &&
		a.Reasoning == b.Reasoning && a.Total == b.Total
}

func (h modelHook) conversationInput(f *os.File, end int64) conversationPart {
	return h.conversationInputFiltered(f, end, true)
}

func (h modelHook) conversationInputFiltered(f *os.File, end int64, allowTools bool) conversationPart {
	var part conversationPart
	start := max(0, end-maxRolloutSlice)
	data, ok := rolloutSlice(f, start, end)
	if !ok {
		return part
	}
	if start > 0 {
		_, data, _ = bytes.Cut(data, []byte{'\n'})
	}
	knownBoundary, afterModelRequest := false, false
	walkRollout(data, func(row conversationRolloutRow, line []byte) {
		p := row.Payload
		switch {
		case row.Type == "event_msg" && p.Type == "task_started":
			part = conversationPart{}
			knownBoundary, afterModelRequest = p.TurnID == h.TurnID, false
		case row.Type == "token_usage_record":
			part = conversationPart{}
			knownBoundary, afterModelRequest = p.TurnID == h.TurnID, p.TurnID == h.TurnID
		case row.Type == "event_msg" && p.Type == "item_completed" && p.Item.Type == "UserMessage" && p.TurnID == h.TurnID:
			for _, c := range p.Item.Content {
				if c.Type == "text" && c.Text != "" {
					item, _ := json.Marshal(map[string]string{"role": "user", "content": c.Text})
					part.append(item)
					knownBoundary = true
				}
			}
		case allowTools && afterModelRequest && row.Type == "response_item" && (p.Type == "function_call_output" || p.Type == "custom_tool_call_output"):
			part.append(rolloutPayload(line))
		}
	})
	if !knownBoundary {
		return conversationPart{}
	}
	return part
}

func rolloutPayload(line []byte) json.RawMessage {
	var row struct {
		Payload json.RawMessage `json:"payload"`
	}
	_ = json.Unmarshal(line, &row)
	return row.Payload
}
