package database

import (
	"context"
	"time"

	"github.com/codex2api/internal/liveupdates"
	"github.com/codex2api/internal/localusage"
	"github.com/codex2api/internal/toolcall"
	"github.com/tidwall/gjson"
)

const localUsageUltraEffort = "ultra"

// RecordLocalUsage acknowledges reports only once the IDs, logs and rollups are durable.
func (db *DB) RecordLocalUsage(ctx context.Context, events []localusage.Event) error {
	return db.RecordLocalUsageBatch(ctx, localusage.Batch{Events: events})
}

func (db *DB) RecordLocalUsageBatch(ctx context.Context, batch localusage.Batch) error {
	return db.RecordLocalUsageBatchFromIP(ctx, batch, "")
}

func (db *DB) RecordLocalUsageBatchFromIP(ctx context.Context, batch localusage.Batch, clientIP string) error {
	return db.withSQLiteWriteLock(ctx, func() error { return db.recordLocalUsage(ctx, batch, clientIP) })
}

func (db *DB) recordLocalUsage(ctx context.Context, batch localusage.Batch, clientIP string) error {
	events := batch.Events
	tx, err := db.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	entries := make([]usageLogEntry, 0, len(events))
	ids := make([]int64, 0, len(events))
	enriched := false
	now := time.Now()
	for _, q := range batch.QuotaSamples {
		if !q.Valid(now) {
			continue
		}
		updated, err := recordLocalQuotaSample(ctx, tx, q)
		if err != nil {
			return err
		}
		enriched = enriched || updated
	}
	for _, event := range events {
		event.Tokens.CacheWrite = event.Tokens.SanitizedCacheWrite()
		result, err := tx.ExecContext(ctx, `INSERT INTO local_usage_report_ids (id) VALUES ($1) ON CONFLICT (id) DO NOTHING`, event.ID)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if inserted == 0 {
			if event.WeeklyQuota != nil {
				updated, err := enrichLocalWeeklyQuota(ctx, tx, event)
				if err != nil {
					return err
				}
				enriched = enriched || updated
			}
			continue
		}

		t := event.Tokens
		m := event.RequestMetadata.Sanitized()
		entry := usageLogEntry{
			ToolCall:      event.ToolCall,
			StoreUsageLog: true, Channel: UpstreamChannelCodex, StatusCode: 200,
			RequestID: "codex-local-" + event.ID, CreatedAt: event.CreatedAt,
			Endpoint: localusage.Endpoint, InboundEndpoint: localusage.Endpoint, ClientIP: clientIP,
			Model: event.Model, EffectiveModel: event.Model, QuotaPlan: localUsageQuotaPlan(),
			PromptTokens: int(t.Input), InputTokens: int(t.Input), CompletionTokens: int(t.Output),
			OutputTokens: int(t.Output), TotalTokens: int(t.Total), CachedTokens: int(t.Cached), ReasoningTokens: int(t.Reasoning),
		}
		if body := event.Conversation; body != nil && body.Valid() && !entry.ToolCall {
			entry.ToolCall = toolcall.InResponse(gjson.ParseBytes(body.Response))
		}
		if m != nil {
			entry.ReasoningEffort, entry.EffectiveReasoningEffort = m.ReasoningEffort, m.EffectiveReasoningEffort
			entry.Ultra = m.ReasoningEffort == localUsageUltraEffort || m.EffectiveReasoningEffort == localUsageUltraEffort
			entry.ServiceTier, entry.ActualServiceTier, entry.RequestedServiceTier = m.Speed, m.Speed, m.RequestedSpeed
			if m.DurationMs != nil {
				entry.DurationMs = int(*m.DurationMs)
			}
			if m.FirstTokenMs != nil {
				entry.FirstTokenMs = int(*m.FirstTokenMs)
			}
			entry.Stream = m.Stream != nil && *m.Stream
			entry.ViaWebsocket = m.ViaWebsocket != nil && *m.ViaWebsocket
		}
		attribution := UsageLogInput{Stream: true}
		setDefaultStreamingAPIKey(ctx, tx, &attribution)
		entry.APIKeyID, entry.APIKeyName, entry.APIKeyMasked = attribution.APIKeyID, attribution.APIKeyName, attribution.APIKeyMasked
		if entry.QuotaPlan != "" && entry.APIKeyID > 0 {
			priced := UsageLog{
				InboundEndpoint: localusage.Endpoint, Model: event.Model, CreatedAt: event.CreatedAt,
				InputTokens: entry.InputTokens, OutputTokens: entry.OutputTokens, CachedTokens: entry.CachedTokens,
				LocalRequestMetadata: m,
			}
			priced.populateLocalAPIReference()
			if priced.LocalAPIReference != nil {
				entry.AccountBilled, entry.UserBilled = priced.LocalAPIReference.USD, priced.LocalAPIReference.USD
				entry.BillingServiceTier = priced.LocalAPIReference.Speed
			}
		}
		batch := []usageLogEntry{entry}
		var insertedIDs []int64
		if db.isSQLite() {
			insertedIDs, err = db.insertSQLiteUsageLogRows(ctx, tx, batch)
		} else {
			insertedIDs, err = db.batchInsertLogsChunk(ctx, tx, batch)
		}
		if err != nil {
			return err
		}
		id := insertedIDs[0]
		if m != nil || t.CacheWrite != nil {
			if err := recordLocalUsageRequestMetadata(ctx, tx, id, m, t.CacheWrite); err != nil {
				return err
			}
		}
		if err := bindLocalUsageEvent(ctx, tx, id, event); err != nil {
			return err
		}
		if event.WeeklyQuota != nil {
			if _, err := recordLocalWeeklyQuota(ctx, tx, id, event); err != nil {
				return err
			}
		}
		if body := event.Conversation; body != nil && body.Valid() {
			if err := storeConversation(ctx, tx, &Conversation{
				RequestID: entry.RequestID, Endpoint: localusage.Endpoint, CreatedAt: event.CreatedAt.Unix(),
				RequestBody: string(body.Request), ResponseBody: string(body.Response),
				ContentType: "application/json", Truncated: body.Truncated,
			}); err != nil {
				return err
			}
		}
		ids = append(ids, id)
		entries = append(entries, entry)
	}

	if err := db.applyUsageAccounting(ctx, tx, entries, entries, ids); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if len(ids) > 0 || enriched {
		liveupdates.Publish(liveupdates.Usage, 0)
	}
	return nil
}
