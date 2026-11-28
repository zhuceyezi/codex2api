// codex-usage-reporter runs once per Codex hook invocation.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/codex2api/internal/localusage"
)

const configName = "codex2api-usage.json"

type settings struct {
	GeneratedImagesSince time.Time `json:"generated_images_since,omitempty"`
	Endpoint             string    `json:"endpoint"`
	Token                string    `json:"token"`
	QuotaPoolID          string    `json:"quota_pool_id,omitempty"`
	QuotaCodexPath       string    `json:"quota_codex_path,omitempty"`
}

func main() {
	if err := run(os.Args[1:], os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, "codex2api usage:", err)
		os.Exit(1)
	}
}

func run(args []string, input io.Reader) error {
	if len(args) != 1 || (args[0] != "start" && args[0] != "record" && args[0] != "flush" && args[0] != "sample" && args[0] != "images") {
		return errors.New("expected start, record, flush, sample, or images")
	}
	if os.Getenv("CODEX_SKIP_USAGE_REPORT") == "1" {
		return nil
	}
	cfg, err := loadSettings()
	if errors.Is(err, os.ErrNotExist) {
		if args[0] == "sample" {
			return errors.New("quota sampling needs an explicit codex2api-usage.json configuration")
		}
		return nil
	}
	if err != nil {
		return err
	}
	data := os.Getenv("PLUGIN_DATA")
	if data == "" {
		return errors.New("PLUGIN_DATA is missing")
	}
	queue := filepath.Join(data, "pending")
	switch args[0] {
	case "flush":
		err := flush(queue, cfg, "")
		flushGeneratedImage(data, cfg)
		return err
	case "sample":
		return sampleQuota(queue, cfg)
	}

	var payload modelHook
	if err := json.NewDecoder(io.LimitReader(input, 1<<20)).Decode(&payload); err != nil {
		return errors.New("could not decode the Codex hook event")
	}
	home, _ := codexHome()
	checkpoint := payload.checkpointFile(data, cfg.Token)
	if args[0] == "images" {
		if payload.Event == "Stop" || payload.Event == "PostModelRequest" {
			payload.queueGeneratedImages(home, data, cfg)
			flushGeneratedImage(data, cfg)
		}
		return nil
	}
	if args[0] == "start" {
		if payload.Event == "PreModelRequest" {
			payload.markConversationStart(home, checkpoint)
		}
		return nil
	}
	if payload.Event != "PostModelRequest" || payload.Status != "completed" || payload.Usage == nil {
		return nil
	}

	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	now := time.Now().UTC()
	event := localusage.Event{ID: hex.EncodeToString(id[:]), CreatedAt: now, Model: payload.Model, Tokens: *payload.Usage}
	if !cfg.GeneratedImagesSince.IsZero() && !now.Before(cfg.GeneratedImagesSince) && (payload.SamplingKind == "" || payload.SamplingKind == "sampling") {
		if id := generatedImageEventID(cfg.Token, payload.SessionID, payload.TurnID, payload.ResponseID); id != "" {
			event.ID = id
		}
	}
	if !event.Valid(now) {
		return nil
	}
	event.Conversation, event.ToolCall = payload.currentConversation(home, checkpoint)
	event.Tokens.CacheWrite = event.Tokens.SanitizedCacheWrite()
	event.RequestMetadata = payload.metadata(home, cfg.Token, os.Getenv("CODEX_LOCAL_USAGE_CLIENT"))
	event.QuotaPoolID = cfg.QuotaPoolID
	if err := enqueue(queue, event); err != nil {
		return err
	}
	return flush(queue, cfg, event.ID+".json")
}

func codexHome() (string, error) {
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return filepath.Abs(home)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex"), nil
}

func loadSettings() (settings, error) {
	home, err := codexHome()
	if err != nil {
		return settings{}, err
	}
	raw, err := os.ReadFile(filepath.Join(home, configName))
	if err != nil {
		return settings{}, err
	}
	var cfg settings
	if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &cfg); err != nil {
		return settings{}, errors.New("invalid " + configName)
	}
	if cfg.QuotaPoolID != "" {
		if b, err := hex.DecodeString(cfg.QuotaPoolID); err != nil || len(b) != 16 || strings.ToLower(cfg.QuotaPoolID) != cfg.QuotaPoolID {
			return settings{}, errors.New("quota_pool_id must be 32 lowercase hexadecimal characters")
		}
	}
	cfg.Token = strings.TrimSpace(cfg.Token)
	if len(cfg.Token) < 32 || strings.ContainsAny(cfg.Token, " \t\r\n") {
		return settings{}, errors.New("expected a dedicated reporting token of at least 32 characters")
	}
	target, err := url.Parse(cfg.Endpoint)
	if err != nil || target.Hostname() == "" || target.User != nil || target.Fragment != "" ||
		target.RawQuery != "" || !strings.HasSuffix(target.Path, localusage.Path) {
		return settings{}, errors.New("expected the full codex2api reporting URL")
	}
	host := target.Hostname()
	loopback := host == "localhost" || net.ParseIP(host).IsLoopback()
	if target.Scheme != "https" && !(loopback && target.Scheme == "http") {
		return settings{}, errors.New("the reporting URL requires HTTPS, except on loopback")
	}
	return cfg, nil
}

func enqueue(queue string, event localusage.Event) error {
	return enqueueObserved(queue, event.ID+".json", event)
}

func enqueueObserved(queue, name string, entry any) error {
	if err := os.MkdirAll(queue, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(queue, ".write-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())

	writeErr := json.NewEncoder(file).Encode(entry)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(queue, name))
}

func flush(queue string, cfg settings, newest string) error {
	files, err := os.ReadDir(queue)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Send the new event immediately, even if there is an older backlog.
	names := make([]string, 0, len(files))
	if newest != "" {
		names = append(names, newest)
	}
	for _, file := range files {
		name := file.Name()
		if file.Type().IsRegular() && name != newest && strings.HasSuffix(name, ".json") {
			names = append(names, name)
		}
	}
	var batch localusage.Batch
	var paths []string
	queuedBytes := 0
	gaugeQueue := quotaQueue(queue)
	gauges, err := os.ReadDir(gaugeQueue)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, file := range gauges {
		if !file.Type().IsRegular() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		path := filepath.Join(gaugeQueue, file.Name())
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		var sample localusage.QuotaSample
		if err := json.Unmarshal(raw, &sample); err != nil || !sample.Valid(time.Now().UTC()) {
			// A damaged optional gauge must not block ordinary event delivery.
			continue
		}
		batch.QuotaSamples = append(batch.QuotaSamples, sample)
		queuedBytes += len(raw)
		paths = append(paths, path)
		if len(batch.QuotaSamples) == maxPendingGaugeBatch {
			break
		}
	}
	for _, name := range names {
		path := filepath.Join(queue, name)
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue // Another hook just delivered this record.
		}
		if err != nil {
			return err
		}
		var event localusage.Event
		if err := json.Unmarshal(raw, &event); err != nil {
			return fmt.Errorf("invalid queued event %s", name)
		}
		if queuedBytes+len(raw)+localusage.MaxBatch+128 > localusage.MaxBody {
			continue
		}
		batch.Events = append(batch.Events, event)
		queuedBytes += len(raw)
		paths = append(paths, path)
		if len(paths) == localusage.MaxBatch {
			break
		}
	}
	if len(paths) == 0 {
		return nil
	}

	body, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("could not create the reporting request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	client := http.Client{
		Timeout: 800 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	res, err := client.Do(req)
	if err != nil {
		return nil // Network failures leave the batch queued.
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		if res.StatusCode >= 400 && res.StatusCode < 500 && res.StatusCode != http.StatusTooManyRequests {
			return fmt.Errorf("reporting endpoint returned HTTP %d; the batch is still queued", res.StatusCode)
		}
		return nil
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
