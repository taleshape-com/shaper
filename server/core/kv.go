// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/nats-io/nats.go/jetstream"
)

var ErrKVKeyNotFound = errors.New("kv key not found")

const (
	KVBucketConfig        = "config"
	KVBucketTmpDashboards = "tmp_dashboards"
	KVBucketDownloads     = "downloads"

	CONFIG_KEY_MIGRATED_TO        = "migrated-to"
	CONFIG_KEY_MIGRATED_FROM_NATS = "migrated-from-nats"
)

type KVEntry struct {
	Value     []byte
	CreatedAt time.Time
}

func (app *App) natsKVBucket(bucket string) jetstream.KeyValue {
	switch bucket {
	case KVBucketConfig:
		return app.ConfigKV
	case KVBucketTmpDashboards:
		return app.TmpDashboardsKv
	case KVBucketDownloads:
		return app.DownloadsKv
	default:
		return nil
	}
}

func (app *App) kvBucketTTL(bucket string) time.Duration {
	switch bucket {
	case KVBucketTmpDashboards:
		return app.TmpDashboardsTTL
	case KVBucketDownloads:
		return app.DownloadsTTL
	default:
		return 0
	}
}

// KVHasBucket reports whether the given KV bucket is configured and available.
func (app *App) KVHasBucket(bucket string) bool {
	if app == nil {
		return false
	}
	if app.IsNATSMode() {
		return app.natsKVBucket(bucket) != nil
	}
	return app.Sqlite != nil
}

// KVGet retrieves a value from the configured KV store (NATS KV in NATS mode, kv_store table in direct DB mode).
func (app *App) KVGet(ctx context.Context, bucket, key string) (KVEntry, error) {
	if app.IsNATSMode() {
		kv := app.natsKVBucket(bucket)
		if kv == nil {
			return KVEntry{}, ErrKVKeyNotFound
		}
		entry, err := kv.Get(ctx, key)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				return KVEntry{}, ErrKVKeyNotFound
			}
			return KVEntry{}, err
		}
		return KVEntry{
			Value:     entry.Value(),
			CreatedAt: entry.Created(),
		}, nil
	}

	return dbKVGet(ctx, app.Sqlite, bucket, key)
}

// KVPut stores a value in the configured KV store. If ttl is 0, the bucket's default TTL is used (none for config).
func (app *App) KVPut(ctx context.Context, bucket, key string, value []byte) error {
	if app.IsNATSMode() {
		kv := app.natsKVBucket(bucket)
		if kv == nil {
			return fmt.Errorf("KV bucket %q is not initialized", bucket)
		}
		_, err := kv.Put(ctx, key, value)
		return err
	}

	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		defer rt.sqliteWriteMu.Unlock()
	}
	return dbKVPut(ctx, app.Sqlite, bucket, key, value, app.kvBucketTTL(bucket))
}

// KVDelete removes a key from the configured KV store.
func (app *App) KVDelete(ctx context.Context, bucket, key string) error {
	if app.IsNATSMode() {
		kv := app.natsKVBucket(bucket)
		if kv == nil {
			return nil
		}
		return kv.Purge(ctx, key)
	}

	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		defer rt.sqliteWriteMu.Unlock()
	}
	_, err := app.Sqlite.ExecContext(ctx, `DELETE FROM kv_store WHERE bucket = $1 AND key = $2`, bucket, key)
	return err
}

func dbKVGet(ctx context.Context, db *sqlx.DB, bucket, key string) (KVEntry, error) {
	if db == nil {
		return KVEntry{}, ErrKVKeyNotFound
	}
	var row struct {
		Value     []byte    `db:"value"`
		CreatedAt time.Time `db:"created_at"`
	}
	err := db.GetContext(ctx, &row,
		`SELECT value, created_at FROM kv_store
		 WHERE bucket = $1 AND key = $2 AND (expires_at IS NULL OR expires_at > $3)`,
		bucket, key, time.Now().UTC(),
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return KVEntry{}, ErrKVKeyNotFound
		}
		return KVEntry{}, err
	}
	return KVEntry{
		Value:     row.Value,
		CreatedAt: row.CreatedAt,
	}, nil
}

func dbKVPut(ctx context.Context, db *sqlx.DB, bucket, key string, value []byte, ttl time.Duration) error {
	if db == nil {
		return fmt.Errorf("state database is not initialized")
	}
	now := time.Now().UTC()
	var expiresAt *time.Time
	if ttl > 0 {
		t := now.Add(ttl)
		expiresAt = &t
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO kv_store (bucket, key, value, created_at, expires_at, byte_size)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT(bucket, key) DO UPDATE SET value = $3, created_at = $4, expires_at = $5, byte_size = $6`,
		bucket, key, value, now, expiresAt, len(value),
	)
	return err
}

// CleanupExpiredKV deletes expired entries from kv_store.
func CleanupExpiredKV(ctx context.Context, db *sqlx.DB) (int64, error) {
	if db == nil {
		return 0, nil
	}
	res, err := db.ExecContext(ctx,
		`DELETE FROM kv_store WHERE expires_at IS NOT NULL AND expires_at <= $1`,
		time.Now().UTC(),
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
