package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/codex2api/internal/localusage"
)

const generatedImageExists = "EXISTS (SELECT 1 FROM codex_local_generated_images gi WHERE gi.request_id=u.request_id)"

var ErrGeneratedImagePending = errors.New("generated image has no matching local usage")

func (db *DB) StoreLocalGeneratedImage(ctx context.Context, a localusage.GeneratedImage) error {
	if !a.Valid() {
		return errors.New("invalid generated image")
	}
	return db.withSQLiteWriteLock(ctx, func() error {
		rid := "codex-local-" + a.EventID
		var created any
		err := db.conn.QueryRowContext(ctx, "SELECT created_at FROM usage_logs WHERE request_id=$1 AND endpoint='codex-local' AND tool_call ORDER BY id LIMIT 1", rid).Scan(&created)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrGeneratedImagePending
		}
		if err != nil {
			return err
		}
		when, err := parseDBTimeValue(created)
		if err != nil {
			return err
		}
		days, err := db.ConversationRetentionDays(ctx)
		if err != nil {
			return err
		}
		if when.Before(time.Now().Add(-time.Duration(days) * 24 * time.Hour)) {
			return nil
		}
		sum := sha256.Sum256(a.PNG)
		_, err = db.conn.ExecContext(ctx, "INSERT INTO codex_local_generated_images(request_id, digest, created_at, png) SELECT $1,$2,$3,$4 WHERE (SELECT COUNT(*) FROM codex_local_generated_images WHERE request_id=$1)<4 ON CONFLICT DO NOTHING", rid, hex.EncodeToString(sum[:]), when.Unix(), a.PNG)
		return err
	})
}

func (db *DB) conversationGeneratedImages(ctx context.Context, logID, cutoff int64) (string, int64, [][]byte, error) {
	rows, err := db.conn.QueryContext(ctx, "SELECT gi.request_id, gi.created_at, gi.png FROM codex_local_generated_images gi JOIN usage_logs u ON u.request_id=gi.request_id WHERE u.id=$1 AND u.inbound_endpoint='codex-local' AND gi.created_at >= $2 ORDER BY gi.digest LIMIT 4", logID, cutoff)
	if err != nil {
		return "", 0, nil, err
	}
	defer rows.Close()
	var rid string
	var created int64
	var imgs [][]byte
	for rows.Next() {
		var png []byte
		if err := rows.Scan(&rid, &created, &png); err != nil {
			return "", 0, nil, err
		}
		imgs = append(imgs, png)
	}
	return rid, created, imgs, rows.Err()
}
