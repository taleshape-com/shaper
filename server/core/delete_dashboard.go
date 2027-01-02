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
)

type DeleteDashboardPayload struct {
	ID        string    `json:"id"`
	TimeStamp time.Time `json:"timestamp"`
	// NOTE: Not used, but might want to log this in the future
	DeletedBy string `json:"deletedBy"`
}

func DeleteDashboard(app *App, ctx context.Context, id string) error {
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	if strings.HasPrefix(id, TMP_DASHBOARD_PREFIX) {
		if app.NoCustomSQL {
			return fmt.Errorf("custom SQL is disabled")
		}
		if !app.KVHasBucket(KVBucketTmpDashboards) {
			return ErrDashboardNotFound
		}
		if !app.IsNATSMode() {
			return deleteTmpDashboardDirect(app, ctx, actor, id)
		}
		tracker := app.getTmpDashboardTracker()
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		entry, err := app.TmpDashboardsKv.Get(ctx, id)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				tracker.deleteLocked(id)
				return ErrDashboardNotFound
			}
			return fmt.Errorf("failed to get temporary dashboard: %w", err)
		}
		var d TmpDashboard
		if err := json.Unmarshal(entry.Value(), &d); err != nil {
			return fmt.Errorf("failed to unmarshal temporary dashboard: %w", err)
		}
		isRestrictedCaller := actor.Type == ActorAPIKey || actor.Type == ActorAPIToken || actor.IsScoped()
		if isRestrictedCaller && d.CreatedBy != "" && d.CreatedBy != actor.String() {
			return fmt.Errorf("%w: cannot delete temporary dashboard owned by another caller", ErrForbidden)
		}
		if err := app.TmpDashboardsKv.Purge(ctx, id); err != nil {
			return fmt.Errorf("failed to delete temporary dashboard: %w", err)
		}
		tracker.deleteLocked(id)
		return nil
	}
	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM apps WHERE id = $1 AND type = 'dashboard'`, id)
	if err != nil {
		return fmt.Errorf("failed to query dashboard: %w", err)
	}
	if count == 0 {
		return ErrDashboardNotFound
	}
	err = app.SubmitState(ctx, "delete_dashboard", DeleteDashboardPayload{
		ID:        id,
		TimeStamp: time.Now(),
		DeletedBy: actor.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to submit dashboard deletion: %w", err)
	}
	return nil
}

func HandleDeleteDashboard(app *App, data []byte) bool {
	var payload DeleteDashboardPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal delete dashboard payload", slog.Any("error", err))
		return false
	}
	_, err = app.Sqlite.Exec(
		`DELETE FROM apps WHERE id = $1 AND type = 'dashboard'`, payload.ID)
	if err != nil {
		app.Logger.Error("failed to execute DELETE statement", slog.Any("error", err))
		return false
	}
	app.InvalidateDashboardThumbnail(payload.ID)
	return true
}
