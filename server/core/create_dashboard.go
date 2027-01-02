// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nrednav/cuid2"
)

const (
	// MaxTmpDashboardsPerActor caps concurrent active temporary dashboards per caller
	// (oldest entries for that caller are evicted automatically when exceeded).
	MaxTmpDashboardsPerActor = 1000
	// MaxTmpDashboardsTotal caps total concurrent active temporary dashboards across all callers.
	MaxTmpDashboardsTotal = 5000
	// MaxTmpDashboardsTotalBytes caps total stored bytes of temporary dashboards across all callers
	// (matching NATS KV MaxBytes = 256 MiB).
	MaxTmpDashboardsTotalBytes = 256 * 1024 * 1024
	// MaxTmpDashboardBytesPerActor caps total stored bytes of temporary dashboards per caller
	// (oldest entries for that caller are evicted automatically when exceeded).
	MaxTmpDashboardBytesPerActor = 50 * 1024 * 1024 // 50 MiB
	// MaxTmpDashboardValueSize caps the serialized size of a single temporary dashboard.
	MaxTmpDashboardValueSize = 2 * 1024 * 1024 // 2 MiB
)

type tmpDashboardMeta struct {
	createdBy string
	size      int64
	createdAt time.Time
	seq       uint64
}

type tmpDashboardTracker struct {
	mu      sync.Mutex
	kv      jetstream.KeyValue
	seeded  bool
	seq     uint64
	entries map[string]tmpDashboardMeta
}

var (
	ErrTmpDashboardQuotaExceeded = errors.New("temporary dashboard quota exceeded")
	ErrForbidden                 = errors.New("forbidden")
)

type CreateDashboardPayload struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	Path      string    `json:"path"`
	Name      string    `json:"name"`
	Content   string    `json:"content"`
	CreatedBy string    `json:"createdBy"`
}

type TmpDashboard struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	Content   string `json:"content"`
	CreatedBy string `json:"createdBy,omitempty"`
}

func CreateDashboard(app *App, ctx context.Context, name string, content string, path string, temporary bool, requestedID string) (string, error) {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return "", fmt.Errorf("no actor in context")
	}
	id := strings.TrimSpace(requestedID)
	if id == "" {
		id = cuid2.Generate()
	}
	if temporary {
		if app.NoCustomSQL {
			return "", fmt.Errorf("custom SQL is disabled")
		}
		if !app.KVHasBucket(KVBucketTmpDashboards) {
			return "", fmt.Errorf("temporary dashboards storage is not configured")
		}
		key := TMP_DASHBOARD_PREFIX + id
		if !app.IsNATSMode() {
			if err := putTmpDashboardDirect(app, ctx, actor, key, name, path, content, false); err != nil {
				return "", err
			}
			return key, nil
		}
		d := TmpDashboard{
			Name:      name,
			Path:      path,
			Content:   content,
			CreatedBy: actor.String(),
		}
		j, err := json.Marshal(d)
		if err != nil {
			return "", err
		}
		tracker := app.getTmpDashboardTracker()
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		if err := tracker.enforceQuotaAndEvictLocked(app, ctx, actor.String(), key, int64(len(j)), false); err != nil {
			return "", err
		}
		_, err = app.TmpDashboardsKv.Put(ctx, key, j)
		if err != nil {
			return "", err
		}
		tracker.recordLocked(key, actor.String(), int64(len(j)))
		return key, nil
	}
	// Validate name
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("dashboard name cannot be empty")
	}
	if len(name) > MaxObjectNameLength {
		return "", fmt.Errorf("dashboard name exceeds maximum length (%d characters)", MaxObjectNameLength)
	}
	// Check for duplicate name in same folder
	folderID, err := ResolveFolderPath(app, ctx, path)
	if err != nil {
		folderID = nil
	}
	var count int
	if folderID == nil {
		err = app.Sqlite.GetContext(ctx, &count,
			`SELECT COUNT(*) FROM apps WHERE name = $1 AND folder_id IS NULL AND type = 'dashboard'`, name)
	} else {
		err = app.Sqlite.GetContext(ctx, &count,
			`SELECT COUNT(*) FROM apps WHERE name = $1 AND folder_id = $2 AND type = 'dashboard'`, name, *folderID)
	}
	if err != nil {
		return "", fmt.Errorf("failed to check for duplicate name: %w", err)
	}
	if count > 0 {
		return "", fmt.Errorf("a dashboard with this name already exists in this folder")
	}
	if requestedID != "" {
		var idCount int
		err = app.Sqlite.GetContext(ctx, &idCount,
			`SELECT COUNT(*) FROM apps WHERE id = $1`, id)
		if err != nil {
			return "", fmt.Errorf("failed to check for duplicate dashboard id: %w", err)
		}
		if idCount > 0 {
			return "", fmt.Errorf("a dashboard with this id already exists")
		}
	}
	err = app.SubmitState(ctx, "create_dashboard", CreateDashboardPayload{
		ID:        id,
		Timestamp: time.Now(),
		Path:      path,
		Name:      name,
		Content:   content,
		CreatedBy: actor.String(),
	})
	return id, err
}

func HandleCreateDashboard(app *App, data []byte) bool {
	var payload CreateDashboardPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal create dashboard payload", slog.Any("error", err))
		return false
	}

	folderID, err := ResolveFolderPath(app, context.Background(), payload.Path)
	if err != nil {
		app.Logger.Warn("failed to resolve folder path, creating at root", slog.String("path", payload.Path), slog.Any("error", err))
		folderID = nil
	}

	_, err = app.Sqlite.Exec(
		`INSERT INTO apps (
			id, folder_id, name, content, created_at, updated_at, created_by, updated_by, type
		) VALUES ($1, $2, $3, $4, $5, $5, $6, $6, 'dashboard') ON CONFLICT DO NOTHING`,
		payload.ID, folderID, payload.Name, payload.Content, payload.Timestamp, payload.CreatedBy,
	)
	if err != nil {
		app.Logger.Error("failed to insert dashboard into DB", slog.Any("error", err))
		return false
	}
	return true
}

func (t *tmpDashboardTracker) prepareLocked(app *App, ctx context.Context) error {
	if t.kv != app.TmpDashboardsKv {
		t.kv = app.TmpDashboardsKv
		t.seeded = false
		t.entries = nil
	}
	if !t.seeded {
		t.entries = make(map[string]tmpDashboardMeta)
		keys, err := app.TmpDashboardsKv.Keys(ctx)
		if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
			return fmt.Errorf("failed to check temporary dashboard quota: %w", err)
		}
		now := time.Now()
		for _, k := range keys {
			entry, err := app.TmpDashboardsKv.Get(ctx, k)
			if err != nil {
				if errors.Is(err, jetstream.ErrKeyNotFound) {
					continue
				}
				return fmt.Errorf("failed to check temporary dashboard quota: %w", err)
			}
			var existing TmpDashboard
			_ = json.Unmarshal(entry.Value(), &existing)
			createdAt := entry.Created()
			if createdAt.IsZero() {
				createdAt = now
			}
			t.seq++
			t.entries[k] = tmpDashboardMeta{
				createdBy: existing.CreatedBy,
				size:      int64(len(entry.Value())),
				createdAt: createdAt,
				seq:       t.seq,
			}
		}
		t.seeded = true
	}
	if app.TmpDashboardsTTL > 0 {
		cutoff := time.Now().Add(-app.TmpDashboardsTTL)
		for k, meta := range t.entries {
			if meta.createdAt.Before(cutoff) {
				delete(t.entries, k)
			}
		}
	}
	return nil
}

func (t *tmpDashboardTracker) recordLocked(key string, createdBy string, size int64) {
	if t.entries == nil {
		t.entries = make(map[string]tmpDashboardMeta)
	}
	t.seq++
	t.entries[key] = tmpDashboardMeta{
		createdBy: createdBy,
		size:      size,
		createdAt: time.Now(),
		seq:       t.seq,
	}
}

func (t *tmpDashboardTracker) deleteLocked(key string) {
	delete(t.entries, key)
}

// PurgeTmpDashboard purges a temporary dashboard from KV and removes it from the in-memory quota tracker.
func PurgeTmpDashboard(app *App, ctx context.Context, key string) error {
	if app == nil {
		return nil
	}
	if !app.IsNATSMode() {
		return app.KVDelete(ctx, KVBucketTmpDashboards, key)
	}
	if app.TmpDashboardsKv == nil {
		return nil
	}
	tracker := app.getTmpDashboardTracker()
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	err := app.TmpDashboardsKv.Purge(ctx, key)
	if err == nil || errors.Is(err, jetstream.ErrKeyNotFound) {
		tracker.deleteLocked(key)
	}
	return err
}

func putTmpDashboardDirect(app *App, ctx context.Context, actor *Actor, targetKey string, name string, path string, content string, isUpdate bool) error {
	if app == nil || app.Sqlite == nil {
		return fmt.Errorf("temporary dashboards storage is not configured")
	}
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		defer rt.sqliteWriteMu.Unlock()
	}
	tx, err := beginWriteTx(ctx, app.Sqlite, pgLockKeyForSchema(app.PostgresSchema, pgLockNameTmpDashboard))
	if err != nil {
		return fmt.Errorf("failed to begin temporary dashboard transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	var d TmpDashboard
	ownerKey := actor.String()
	if isUpdate {
		var rawValue []byte
		err := tx.GetContext(ctx, &rawValue,
			`SELECT value FROM kv_store
			 WHERE bucket = $1 AND key = $2 AND (expires_at IS NULL OR expires_at > $3)`,
			KVBucketTmpDashboards, targetKey, now,
		)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrDashboardNotFound
			}
			return fmt.Errorf("failed to get dashboard: %w", err)
		}
		if err := json.Unmarshal(rawValue, &d); err != nil {
			return fmt.Errorf("failed to unmarshal temporary dashboard: %w", err)
		}
		isRestrictedCaller := actor.Type == ActorAPIKey || actor.Type == ActorAPIToken || actor.IsScoped()
		if isRestrictedCaller && d.CreatedBy != "" && d.CreatedBy != actor.String() {
			return fmt.Errorf("%w: cannot modify temporary dashboard owned by another caller", ErrForbidden)
		}
		d.Content = content
		if d.CreatedBy != "" {
			ownerKey = d.CreatedBy
		}
	} else {
		d = TmpDashboard{
			Name:      name,
			Path:      path,
			Content:   content,
			CreatedBy: ownerKey,
		}
	}

	j, err := json.Marshal(d)
	if err != nil {
		return err
	}
	newSize := int64(len(j))
	if newSize > MaxTmpDashboardValueSize {
		return fmt.Errorf("%w (maximum %d bytes per temporary dashboard)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardValueSize)
	}
	if newSize > MaxTmpDashboardBytesPerActor {
		return fmt.Errorf("%w (maximum %d bytes per caller)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardBytesPerActor)
	}

	// Prune expired temporary dashboards first so expired entries never count against quota.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM kv_store WHERE bucket = $1 AND expires_at IS NOT NULL AND expires_at <= $2`,
		KVBucketTmpDashboards, now,
	); err != nil {
		return fmt.Errorf("failed to prune expired temporary dashboards: %w", err)
	}

	// Read only lightweight metadata columns (never value blobs) to enforce per-actor and global quotas.
	type kvMetaRow struct {
		Key       string    `db:"key"`
		Owner     string    `db:"owner"`
		ByteSize  int64     `db:"byte_size"`
		CreatedAt time.Time `db:"created_at"`
	}
	var rows []kvMetaRow
	if err := tx.SelectContext(ctx, &rows,
		`SELECT key, COALESCE(owner, '') AS owner,
		        CASE WHEN byte_size > 0 THEN byte_size ELSE LENGTH(value) END AS byte_size,
		        created_at
		 FROM kv_store
		 WHERE bucket = $1
		 ORDER BY created_at ASC, key ASC`,
		KVBucketTmpDashboards,
	); err != nil {
		return fmt.Errorf("failed to check temporary dashboard quota: %w", err)
	}

	type actorEntry struct {
		key  string
		size int64
	}
	totalCount := 0
	var totalBytes int64
	var actorBytes int64
	var maxCreatedAt time.Time
	var actorEntries []actorEntry
	for _, r := range rows {
		if r.CreatedAt.After(maxCreatedAt) {
			maxCreatedAt = r.CreatedAt
		}
		if r.Key == targetKey {
			continue
		}
		totalCount++
		totalBytes += r.ByteSize
		if r.Owner == ownerKey {
			actorBytes += r.ByteSize
			actorEntries = append(actorEntries, actorEntry{key: r.Key, size: r.ByteSize})
		}
	}

	for len(actorEntries) > 0 && ((!isUpdate && len(actorEntries) >= MaxTmpDashboardsPerActor) ||
		(actorBytes+newSize > MaxTmpDashboardBytesPerActor) ||
		(!isUpdate && totalCount >= MaxTmpDashboardsTotal) ||
		(totalBytes+newSize > MaxTmpDashboardsTotalBytes)) {
		victim := actorEntries[0]
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM kv_store WHERE bucket = $1 AND key = $2`,
			KVBucketTmpDashboards, victim.key,
		); err != nil {
			return fmt.Errorf("failed to evict oldest temporary dashboard: %w", err)
		}
		actorEntries = actorEntries[1:]
		actorBytes -= victim.size
		totalBytes -= victim.size
		totalCount--
	}

	if !isUpdate && totalCount >= MaxTmpDashboardsTotal {
		return fmt.Errorf("%w (maximum %d total temporary dashboards)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardsTotal)
	}
	if totalBytes+newSize > MaxTmpDashboardsTotalBytes {
		return fmt.Errorf("%w (maximum %d total temporary dashboard bytes)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardsTotalBytes)
	}

	// Ensure created_at is strictly monotonic (microsecond granularity for Postgres TIMESTAMPTZ)
	// so oldest-first eviction never depends on random CUID2 key ordering.
	if !maxCreatedAt.IsZero() && !now.After(maxCreatedAt) {
		now = maxCreatedAt.Add(time.Microsecond)
	}

	var expiresAt *time.Time
	if ttl := app.kvBucketTTL(KVBucketTmpDashboards); ttl > 0 {
		t := now.Add(ttl)
		expiresAt = &t
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO kv_store (bucket, key, value, created_at, expires_at, owner, byte_size)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT(bucket, key) DO UPDATE SET value = $3, created_at = $4, expires_at = $5, owner = $6, byte_size = $7`,
		KVBucketTmpDashboards, targetKey, j, now, expiresAt, ownerKey, newSize,
	); err != nil {
		return err
	}

	return tx.Commit()
}

func deleteTmpDashboardDirect(app *App, ctx context.Context, actor *Actor, targetKey string) error {
	if app == nil || app.Sqlite == nil {
		return ErrDashboardNotFound
	}
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		defer rt.sqliteWriteMu.Unlock()
	}
	tx, err := beginWriteTx(ctx, app.Sqlite, pgLockKeyForSchema(app.PostgresSchema, pgLockNameTmpDashboard))
	if err != nil {
		return fmt.Errorf("failed to begin temporary dashboard deletion transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var rawValue []byte
	err = tx.GetContext(ctx, &rawValue,
		`SELECT value FROM kv_store
		 WHERE bucket = $1 AND key = $2 AND (expires_at IS NULL OR expires_at > $3)`,
		KVBucketTmpDashboards, targetKey, time.Now().UTC(),
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDashboardNotFound
		}
		return fmt.Errorf("failed to get temporary dashboard: %w", err)
	}
	var d TmpDashboard
	if err := json.Unmarshal(rawValue, &d); err != nil {
		return fmt.Errorf("failed to unmarshal temporary dashboard: %w", err)
	}
	isRestrictedCaller := actor.Type == ActorAPIKey || actor.Type == ActorAPIToken || actor.IsScoped()
	if isRestrictedCaller && d.CreatedBy != "" && d.CreatedBy != actor.String() {
		return fmt.Errorf("%w: cannot delete temporary dashboard owned by another caller", ErrForbidden)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM kv_store WHERE bucket = $1 AND key = $2`,
		KVBucketTmpDashboards, targetKey,
	); err != nil {
		return fmt.Errorf("failed to delete temporary dashboard: %w", err)
	}
	return tx.Commit()
}

func (t *tmpDashboardTracker) enforceQuotaAndEvictLocked(app *App, ctx context.Context, actorKey string, targetKey string, newSize int64, isUpdate bool) error {
	if newSize > MaxTmpDashboardValueSize {
		return fmt.Errorf("%w (maximum %d bytes per temporary dashboard)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardValueSize)
	}
	if newSize > MaxTmpDashboardBytesPerActor {
		return fmt.Errorf("%w (maximum %d bytes per caller)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardBytesPerActor)
	}
	if err := t.prepareLocked(app, ctx); err != nil {
		return err
	}

	type keyedMeta struct {
		key  string
		meta tmpDashboardMeta
	}
	totalCount := 0
	var actorBytes int64
	var actorEntries []keyedMeta
	for k, meta := range t.entries {
		if k == targetKey {
			// Overwriting an existing key replaces its slot and byte usage
			continue
		}
		totalCount++
		if meta.createdBy == actorKey {
			actorBytes += meta.size
			actorEntries = append(actorEntries, keyedMeta{key: k, meta: meta})
		}
	}

	needsEvict := (!isUpdate && len(actorEntries) >= MaxTmpDashboardsPerActor) ||
		(actorBytes+newSize > MaxTmpDashboardBytesPerActor) ||
		(!isUpdate && totalCount >= MaxTmpDashboardsTotal && len(actorEntries) > 0)

	if needsEvict {
		sort.Slice(actorEntries, func(i, j int) bool {
			if !actorEntries[i].meta.createdAt.Equal(actorEntries[j].meta.createdAt) {
				return actorEntries[i].meta.createdAt.Before(actorEntries[j].meta.createdAt)
			}
			return actorEntries[i].meta.seq < actorEntries[j].meta.seq
		})
		for len(actorEntries) > 0 && ((!isUpdate && len(actorEntries) >= MaxTmpDashboardsPerActor) ||
			(actorBytes+newSize > MaxTmpDashboardBytesPerActor) ||
			(!isUpdate && totalCount >= MaxTmpDashboardsTotal)) {
			victim := actorEntries[0]
			if err := app.TmpDashboardsKv.Purge(ctx, victim.key); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
				return fmt.Errorf("failed to evict oldest temporary dashboard: %w", err)
			}
			delete(t.entries, victim.key)
			actorEntries = actorEntries[1:]
			actorBytes -= victim.meta.size
			totalCount--
		}
	}

	if !isUpdate && totalCount >= MaxTmpDashboardsTotal {
		return fmt.Errorf("%w (maximum %d total temporary dashboards)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardsTotal)
	}
	return nil
}
