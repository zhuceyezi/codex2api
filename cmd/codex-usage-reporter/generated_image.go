package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/codex2api/internal/localusage"
	"github.com/tidwall/gjson"
)

var nativeImageInvocation = regexp.MustCompile(`\btools\.image_gen__imagegen\s*\(`)

func generatedImageEventID(token, session, turn, response string) string {
	if !upstreamIdentifier.MatchString(turn) || !upstreamIdentifier.MatchString(session) {
		return ""
	}
	return pseudonym(token, "image-enabled-event", session+"_"+turn, response)
}

// Match an explicit completed generation to the tool output by exact bytes,
// then use the output's call ID and the generating request's recorded response ID.
// No image-search, file-read or input attachment can satisfy this join by itself.
func generatedImages(data []byte, session, thread, turn, token string, since time.Time) []localusage.GeneratedImage {
	if since.IsZero() || turn == "" {
		return nil
	}
	const prefix = "data:image/png;base64,"
	awaiting := map[string]bool{}
	producing := map[string]string{}
	completed := map[[32]byte]string{}
	seen := map[[32]byte]bool{}
	var result []localusage.GeneratedImage
	for len(data) > 0 {
		line, rest, ok := bytes.Cut(data, []byte{'\n'})
		if !ok {
			break
		}
		data = rest
		row := gjson.ParseBytes(line)
		p := row.Get("payload")
		switch row.Get("type").String() {
		case "response_item":
			if p.Get("internal_chat_message_metadata_passthrough.turn_id").String() != turn {
				continue
			}
			call := p.Get("call_id").String()
			if !upstreamIdentifier.MatchString(call) {
				continue
			}
			switch p.Get("type").String() {
			case "custom_tool_call":
				if p.Get("name").String() == "exec" && nativeImageInvocation.MatchString(p.Get("input").String()) {
					awaiting[call] = true
				}
			case "custom_tool_call_output":
				event := producing[call]
				if event == "" {
					clear(completed)
					continue
				}
				for _, v := range p.Get("output").Array() {
					if v.Get("type").String() != "input_image" {
						continue
					}
					uri := v.Get("image_url").String()
					if len(uri) > len(prefix)+base64.StdEncoding.EncodedLen(localusage.MaxGeneratedImageBytes) || len(uri) <= len(prefix) || uri[:len(prefix)] != prefix {
						continue
					}
					encoded := uri[len(prefix):]
					hash := sha256.Sum256([]byte(encoded))
					gen := completed[hash]
					key := sha256.Sum256([]byte(event + gen))
					if gen == "" || seen[key] {
						continue
					}
					b, err := base64.StdEncoding.Strict().DecodeString(encoded)
					a := localusage.GeneratedImage{EventID: event, PNG: b}
					if err == nil && a.Valid() {
						result = append(result, a)
						seen[key] = true
						delete(completed, hash)
					}
				}
				delete(producing, call)
				clear(completed)
			}
		case "token_usage_record":
			if p.Get("turn_id").String() != turn || p.Get("thread_id").String() != thread || p.Get("session_id").String() != session {
				continue
			}
			t, e := time.Parse(time.RFC3339Nano, row.Get("timestamp").String())
			if e == nil && !t.Before(since) {
				event := generatedImageEventID(token, session, turn, p.Get("response_id").String())
				for call := range awaiting {
					producing[call] = event
				}
			}
			clear(awaiting)
		case "event_msg":
			if p.Get("turn_id").String() != turn || p.Get("thread_id").String() != thread || p.Get("type").String() != "item_completed" {
				continue
			}
			i := p.Get("item")
			t, e := time.Parse(time.RFC3339Nano, row.Get("timestamp").String())
			if e != nil || t.Before(since) || i.Get("type").String() != "Extension" || i.Get("kind").String() != "image_gen.generation" || i.Get("status").String() != "completed" {
				continue
			}
			gen := i.Get("generationId").String()
			s := i.Get("result").String()
			if upstreamIdentifier.MatchString(gen) && len(s) > 0 && len(s) <= base64.StdEncoding.EncodedLen(localusage.MaxGeneratedImageBytes) {
				completed[sha256.Sum256([]byte(s))] = gen
			}
		}
	}
	return result
}

func (h modelHook) queueGeneratedImages(home, data string, cfg settings) {
	if cfg.GeneratedImagesSince.IsZero() || !upstreamIdentifier.MatchString(h.TurnID) {
		return
	}
	f, header := h.openRollout(home)
	if f == nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	start := max(0, info.Size()-maxRolloutSlice)
	buf, ok := rolloutSlice(f, start, info.Size())
	if !ok {
		return
	}
	if start > 0 {
		_, buf, _ = bytes.Cut(buf, []byte{'\n'})
	}
	queue := filepath.Join(data, "pending-generated-images")
	for _, a := range generatedImages(buf, h.SessionID, header.ID, h.TurnID, cfg.Token, cfg.GeneratedImagesSince) {
		hash := sha256.Sum256(a.PNG)
		name := a.EventID + "-" + hex.EncodeToString(hash[:16])
		if _, err := os.Stat(filepath.Join(queue, name+".sent")); err == nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(queue, name+".json")); err == nil {
			continue
		}
		_ = enqueueObserved(queue, name+".json", a)
	}
}

func flushGeneratedImage(data string, cfg settings) {
	if cfg.GeneratedImagesSince.IsZero() {
		return
	}
	queue := filepath.Join(data, "pending-generated-images")
	entries, _ := os.ReadDir(queue)
	client := http.Client{Timeout: 1100 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(queue, name)
		if info, err := e.Info(); err != nil || info.Size() > localusage.MaxGeneratedImageBody {
			continue
		} else if time.Since(info.ModTime()) > 24*time.Hour {
			_ = os.Remove(path)
			continue
		}
		if filepath.Ext(name) != ".json" {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		req, err := http.NewRequest(http.MethodPost, cfg.Endpoint+localusage.GeneratedImageSuffix, bytes.NewReader(b))
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return
		}
		io.Copy(io.Discard, io.LimitReader(res.Body, 2048))
		res.Body.Close()
		if res.StatusCode == http.StatusNoContent {
			_ = enqueueObserved(queue, name[:len(name)-5]+".sent", true)
			_ = os.Remove(path)
		}
		return // don't let images delay or block the usage queue
	}
}
