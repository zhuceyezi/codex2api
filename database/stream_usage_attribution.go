package database

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"strings"

	"github.com/codex2api/security"
)

type streamingKeyQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// SetDefaultStreamingAPIKey applies the configured reporting key to anonymous
// streams after authentication, so the fallback cannot grant access.
func (db *DB) SetDefaultStreamingAPIKey(ctx context.Context, input *UsageLogInput) {
	setDefaultStreamingAPIKey(ctx, db.conn, input)
}

func setDefaultStreamingAPIKey(ctx context.Context, db streamingKeyQuery, input *UsageLogInput) {
	if (!input.Stream && !input.ViaWebsocket) || input.APIKeyID != 0 || input.APIKeyName != "" || input.APIKeyMasked != "" {
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("STREAM_USAGE_DEFAULT_API_KEY_ID")), 10, 64)
	if err != nil || id <= 0 {
		return
	}
	var name, key string
	if err := db.QueryRowContext(ctx, "SELECT name, key FROM api_keys WHERE id=$1", id).Scan(&name, &key); err != nil {
		return
	}
	input.APIKeyID, input.APIKeyName, input.APIKeyMasked = id, name, security.MaskAPIKey(key)
}
