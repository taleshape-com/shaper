// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nrednav/cuid2"
)

type Task struct {
	ID              string     `db:"id" json:"id"`
	FolderID        *string    `db:"folder_id" json:"folderId,omitempty"`
	Path            string     `json:"path,omitempty"`
	Name            string     `db:"name" json:"name"`
	Content         string     `db:"content" json:"content"`
	CreatedAt       time.Time  `db:"created_at" json:"createdAt"`
	UpdatedAt       time.Time  `db:"updated_at" json:"updatedAt"`
	CreatedBy       *string    `db:"created_by" json:"createdBy,omitempty"`
	UpdatedBy       *string    `db:"updated_by" json:"updatedBy,omitempty"`
	NextRunAt       *time.Time `db:"next_run_at" json:"nextRunAt,omitempty"`
	NextRunType     *string    `db:"next_run_type" json:"nextRunType,omitempty"`
	LastRunAt       *time.Time `db:"last_run_at" json:"lastRunAt,omitempty"`
	LastRunSuccess  *bool      `db:"last_run_success" json:"lastRunSuccess,omitempty"`
	LastRunDuration *int64     `db:"last_run_duration" json:"lastRunDuration,omitempty"`
}

type CreateTaskPayload struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	Path      string    `json:"path"`
	Name      string    `json:"name"`
	Content   string    `json:"content"`
	CreatedBy string    `json:"createdBy"`
}

type UpdateTaskContentPayload struct {
	ID        string    `json:"id"`
	TimeStamp time.Time `json:"timestamp"`
	Content   string    `json:"content"`
	UpdatedBy string    `json:"updatedBy"`
}

type UpdateTaskNamePayload struct {
	ID        string    `json:"id"`
	TimeStamp time.Time `json:"timestamp"`
	Name      string    `json:"name"`
	UpdatedBy string    `json:"updatedBy"`
}

type DeleteTaskPayload struct {
	ID        string    `json:"id"`
	TimeStamp time.Time `json:"timestamp"`
	// NOTE: Not used, but might want to log this in the future
	DeletedBy string `json:"deletedBy"`
}

func GetTask(app *App, ctx context.Context, id string) (Task, error) {
	if app.NoTasks {
		return Task{}, fmt.Errorf("tasks are disabled")
	}
	var task Task
	err := app.Sqlite.GetContext(ctx, &task,
		`SELECT a.id, a.folder_id, a.name, a.content, a.created_at, a.updated_at, a.created_by, a.updated_by,
						tr.next_run_at,
						tr.next_run_type,
						tr.last_run_at,
		        tr.last_run_success,
		        tr.last_run_duration
		 FROM apps a
		 LEFT JOIN task_runs tr ON tr.task_id = a.id
		 WHERE a.id = $1 AND a.type = 'task'`, id)
	if err != nil {
		return task, fmt.Errorf("failed to get task: %w", err)
	}

	// Resolve folder_id to path
	path, err := ResolveFolderIDToPath(app, ctx, task.FolderID)
	if err != nil {
		// If path resolution fails, default to root
		task.Path = "/"
	} else {
		task.Path = path
	}

	return task, nil
}

func CreateTask(app *App, ctx context.Context, name string, content string, path string, requestedID string) (string, error) {
	if app.NoTasks {
		return "", fmt.Errorf("tasks are disabled")
	}
	actor := ActorFromContext(ctx)
	if actor == nil {
		return "", fmt.Errorf("no actor in context")
	}
	// Validate name
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("task name cannot be empty")
	}
	if len(name) > MaxObjectNameLength {
		return "", fmt.Errorf("task name exceeds maximum length (%d characters)", MaxObjectNameLength)
	}

	// Validate task content against backend rules (e.g., SCHEDULE_ALL / Postgres local-write restrictions)
	if !app.IsNATSMode() {
		_, scheduleType, err := getNextTaskRun(app, ctx, content)
		if err != nil {
			return "", fmt.Errorf("failed to validate task schedule: %w", err)
		}
		if err := ValidateTaskContentForBackend(app, ctx, content, scheduleType); err != nil {
			return "", err
		}
	}

	id := cuid2.Generate()
	if requestedID != "" {
		id = requestedID
	}

	err := app.SubmitState(ctx, "create_task", CreateTaskPayload{
		ID:        id,
		Timestamp: time.Now(),
		Path:      path,
		Name:      name,
		Content:   content,
		CreatedBy: actor.String(),
	})
	return id, err
}

func HandleCreateTask(app *App, data []byte) bool {
	var payload CreateTaskPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal create task payload", slog.Any("error", err))
		return false
	}
	// Resolve path to folder ID, fallback to root if resolution fails
	folderID, err := ResolveFolderPath(app, context.Background(), payload.Path)
	if err != nil {
		app.Logger.Warn("failed to resolve folder path, creating at root", slog.String("path", payload.Path), slog.Any("error", err))
		folderID = nil
	}

	ctx := ContextWithActor(context.Background(), ActorFromString(payload.CreatedBy))
	// Insert into DB
	_, err = app.Sqlite.ExecContext(
		ctx,
		`INSERT INTO apps (
			id, folder_id, name, content, created_at, updated_at, created_by, updated_by, type
		) VALUES ($1, $2, $3, $4, $5, $5, $6, $6, 'task') ON CONFLICT DO NOTHING`,
		payload.ID, folderID, payload.Name, payload.Content, payload.Timestamp, payload.CreatedBy,
	)
	if err != nil {
		app.Logger.Error("failed to insert task into DB", slog.Any("error", err))
		return false
	}
	if !app.NoTasks {
		scheduleAndTrackNextTaskRun(app, ctx, payload.ID, payload.Content)
	}
	return true
}

func SaveTaskContent(app *App, ctx context.Context, id string, content string) error {
	if app.NoTasks {
		return fmt.Errorf("tasks are disabled")
	}
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM apps WHERE id = $1 AND type = 'task'`, id)
	if err != nil {
		return fmt.Errorf("failed to load task: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task not found")
	}
	if !app.IsNATSMode() {
		_, scheduleType, err := getNextTaskRun(app, ctx, content)
		if err != nil {
			return fmt.Errorf("failed to validate task schedule: %w", err)
		}
		if err := ValidateTaskContentForBackend(app, ctx, content, scheduleType); err != nil {
			return err
		}
	}
	err = app.SubmitState(ctx, "update_task_content", UpdateTaskContentPayload{
		ID:        id,
		TimeStamp: time.Now(),
		Content:   content,
		UpdatedBy: actor.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to submit task content update: %w", err)
	}
	return nil
}

func HandleUpdateTaskContent(app *App, data []byte) bool {
	var payload UpdateTaskContentPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal update task content payload", slog.Any("error", err))
		return false
	}
	ctx := ContextWithActor(context.Background(), ActorFromString(payload.UpdatedBy))
	_, err = app.Sqlite.ExecContext(
		ctx,
		`UPDATE apps
		 SET content = $1, updated_at = $2, updated_by = $3
		 WHERE id = $4 AND type = 'task'`,
		payload.Content, payload.TimeStamp, payload.UpdatedBy, payload.ID)
	if err != nil {
		app.Logger.Error("failed to execute UPDATE statement", slog.Any("error", err))
		return false
	}
	if !app.NoTasks {
		scheduleAndTrackNextTaskRun(app, ctx, payload.ID, payload.Content)
	}
	return true
}

func SaveTaskName(app *App, ctx context.Context, id string, name string) error {
	if app.NoTasks {
		return fmt.Errorf("tasks are disabled")
	}
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("task name cannot be empty")
	}
	if len(name) > MaxObjectNameLength {
		return fmt.Errorf("task name exceeds maximum length (%d characters)", MaxObjectNameLength)
	}
	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM apps WHERE id = $1 AND type = 'task'`, id)
	if err != nil {
		return fmt.Errorf("failed to query task: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task not found")
	}
	err = app.SubmitState(ctx, "update_task_name", UpdateTaskNamePayload{
		ID:        id,
		TimeStamp: time.Now(),
		Name:      name,
		UpdatedBy: actor.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to submit task name update: %w", err)
	}
	return nil
}

func HandleUpdateTaskName(app *App, data []byte) bool {
	var payload UpdateTaskNamePayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.Error("failed to unmarshal update task name payload", slog.Any("error", err))
		return false
	}
	_, err = app.Sqlite.Exec(
		`UPDATE apps
		 SET name = $1, updated_at = $2, updated_by = $3
		 WHERE id = $4 AND type = 'task'`,
		payload.Name, payload.TimeStamp, payload.UpdatedBy, payload.ID)
	if err != nil {
		app.Logger.Error("failed to execute UPDATE statement", slog.Any("error", err))
		return false
	}
	return true
}

func DeleteTask(app *App, ctx context.Context, id string) error {
	if app.NoTasks {
		return fmt.Errorf("tasks are disabled")
	}
	actor := ActorFromContext(ctx)
	if actor == nil {
		return fmt.Errorf("no actor in context")
	}
	var count int
	err := app.Sqlite.GetContext(ctx, &count, `SELECT COUNT(*) FROM apps WHERE id = $1 AND type = 'task'`, id)
	if err != nil {
		return fmt.Errorf("failed to load task: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("task not found")
	}
	err = app.SubmitState(ctx, "delete_task", DeleteTaskPayload{
		ID:        id,
		TimeStamp: time.Now(),
		DeletedBy: actor.String(),
	})
	if err != nil {
		return fmt.Errorf("failed to submit task deletion: %w", err)
	}
	return nil
}

func HandleDeleteTask(app *App, data []byte) bool {
	var payload DeleteTaskPayload
	err := json.Unmarshal(data, &payload)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("failed to unmarshal delete task payload", slog.Any("error", err))
		return false
	}
	unscheduleTask(app, payload.ID)
	_, err = app.Sqlite.Exec(
		`DELETE FROM apps WHERE id = $1 AND type = 'task'`, payload.ID)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("failed to execute DELETE statement for task", slog.Any("error", err))
		return false
	}
	_, err = app.Sqlite.Exec(`DELETE FROM task_runs WHERE task_id = $1`, payload.ID)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("failed to execute DELETE statement for task_runs", slog.Any("error", err))
		return false
	}
	return true
}
