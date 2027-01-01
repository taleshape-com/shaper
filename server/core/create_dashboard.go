// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nrednav/cuid2"
)

const (
	// MaxTmpDashboardsPerActor caps concurrent active temporary dashboards per caller.
	MaxTmpDashboardsPerActor = 50
	// MaxTmpDashboardsTotal caps total concurrent active temporary dashboards across all callers.
	MaxTmpDashboardsTotal = 500
	// MaxTmpDashboardBytesPerActor caps total stored bytes of temporary dashboards per caller.
	MaxTmpDashboardBytesPerActor = 10 * 1024 * 1024 // 10 MiB
)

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
		if app.TmpDashboardsKv == nil {
			return "", fmt.Errorf("temporary dashboards storage is not configured")
		}
		key := TMP_DASHBOARD_PREFIX + id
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
		unlock := app.lockTmpDashboard()
		defer unlock()
		if err := checkTmpDashboardQuota(app, ctx, actor.String(), key, int64(len(j)), false); err != nil {
			return "", err
		}
		_, err = app.TmpDashboardsKv.Put(ctx, key, j)
		return key, err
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
		`INSERT OR IGNORE INTO apps (
			id, folder_id, name, content, created_at, updated_at, created_by, updated_by, type
		) VALUES ($1, $2, $3, $4, $5, $5, $6, $6, 'dashboard')`,
		payload.ID, folderID, payload.Name, payload.Content, payload.Timestamp, payload.CreatedBy,
	)
	if err != nil {
		app.Logger.Error("failed to insert dashboard into DB", slog.Any("error", err))
		return false
	}
	return true
}

func checkTmpDashboardQuota(app *App, ctx context.Context, actorKey string, targetKey string, newSize int64, isUpdate bool) error {
	if newSize > MaxTmpDashboardBytesPerActor {
		return fmt.Errorf("%w (maximum %d bytes per caller)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardBytesPerActor)
	}
	keys, err := app.TmpDashboardsKv.Keys(ctx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil
		}
		return fmt.Errorf("failed to check temporary dashboard quota: %w", err)
	}
	totalCount := 0
	actorCount := 0
	var actorBytes int64
	for _, k := range keys {
		if k == targetKey {
			// Overwriting an existing key replaces its slot and byte usage
			continue
		}
		entry, err := app.TmpDashboardsKv.Get(ctx, k)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			return fmt.Errorf("failed to check temporary dashboard quota: %w", err)
		}
		totalCount++
		var existing TmpDashboard
		if err := json.Unmarshal(entry.Value(), &existing); err == nil && existing.CreatedBy == actorKey {
			actorCount++
			actorBytes += int64(len(entry.Value()))
		}
	}
	if !isUpdate {
		if actorCount >= MaxTmpDashboardsPerActor {
			return fmt.Errorf("%w (maximum %d per caller; delete unused temporary dashboards before creating more)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardsPerActor)
		}
		if totalCount >= MaxTmpDashboardsTotal {
			return fmt.Errorf("%w (maximum %d total temporary dashboards)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardsTotal)
		}
	}
	if actorBytes+newSize > MaxTmpDashboardBytesPerActor {
		return fmt.Errorf("%w (maximum %d bytes per caller; delete unused temporary dashboards before creating more)", ErrTmpDashboardQuotaExceeded, MaxTmpDashboardBytesPerActor)
	}
	return nil
}
