// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"shaper/server/util"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type TaskResultPayload struct {
	TaskID        string        `json:"taskId"`
	StartedAt     time.Time     `json:"startedAt"`
	Success       bool          `json:"success"`
	TotalDuration time.Duration `json:"totalDurationMs"`
	NextRunAt     *time.Time    `json:"nextRunAt,omitempty"`
	NextRunType   string        `json:"nextRunType,omitempty"` // "single" or "all"
}

type BroadCastPayload struct {
	NodeID  string `json:"nodeId"`
	Content string `json:"content"`
}

type InitTask struct {
	Content string  `db:"content"`
	Path    *string `db:"path"`
}

func GetInitTasks(app *App, ctx context.Context) ([]InitTask, error) {
	query := `WITH RECURSIVE folder_paths AS (
			SELECT id, name, CAST(name AS TEXT) as full_path, 0 as depth
			FROM folders
			WHERE parent_folder_id IS NULL
			UNION ALL
			SELECT f.id, f.name, fp.full_path || '/' || f.name, fp.depth + 1
			FROM folders f
			JOIN folder_paths fp ON f.parent_folder_id = fp.id
		)
		SELECT
			a.content,
			fp.full_path as path
		FROM task_runs t
		JOIN apps a ON a.id = t.task_id
		LEFT JOIN folder_paths fp ON fp.id = a.folder_id
		WHERE a.type = 'task' AND t.next_run_type = 'init'
		ORDER BY
			CASE WHEN t.next_run_type = 'init' THEN 0 ELSE 1 END,
			depth ASC,
			fp.full_path ASC,
			a.name ASC`

	var tasks []InitTask
	err := app.Sqlite.SelectContext(ctx, &tasks, query)
	return tasks, err
}

func isScheduleQueryCandidate(sqlString string) bool {
	trimmed := strings.TrimSpace(sqlString)
	if !strings.Contains(strings.ToUpper(trimmed), "SCHEDULE") {
		return false
	}
	return matchesPrefix(trimmed, []string{"SELECT"}) ||
		matchesPrefix(trimmed, []string{"WITH"}) ||
		matchesPrefix(trimmed, []string{"FROM"}) ||
		strings.HasPrefix(trimmed, "(")
}

func getNextTaskRun(app *App, ctx context.Context, content string) (*time.Time, string, error) {
	cleanContent := util.StripSQLComments(content)
	sqls, err := util.SplitSQLQueries(cleanContent)
	if err != nil {
		return nil, "", fmt.Errorf("failed to split SQL queries: %w", err)
	}
	if len(sqls) == 0 {
		return nil, "", fmt.Errorf("no SQL queries found in task content")
	}

	var candidateSQLs []string
	for _, sqlString := range sqls {
		if isScheduleQueryCandidate(sqlString) {
			candidateSQLs = append(candidateSQLs, strings.TrimSpace(sqlString))
		}
	}

	if len(candidateSQLs) == 0 {
		return nil, "single", nil
	}

	db, cleanup, err := app.GetDuckDB(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("Error getting DB: %v", err)
	}
	defer cleanup()
	conn, err := db.Connx(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get database connection: %w", err)
	}
	defer conn.Close()

	varPrefix, _ := buildVarPrefix(app, nil, nil)
	for _, sqlString := range candidateSQLs {
		if err := ValidateTaskStatement(app, sqlString); err != nil {
			return nil, "", err
		}
		queryCtx, cancel := withQueryTimeout(ctx, app.queryTimeout())
		rows, err := conn.QueryxContext(queryCtx, varPrefix+sqlString)
		if err != nil {
			cancel()
			if app != nil && app.Logger != nil {
				app.Logger.WithGroup("tasks").Debug("Skipping schedule candidate query due to execution error", slog.Any("error", err))
			}
			continue
		}
		colTypes, err := rows.ColumnTypes()
		if err != nil {
			_ = rows.Close()
			cancel()
			continue
		}
		// A schedule query must return at most 1 row; scan at most 2 rows so we
		// can detect multi-row queries without buffering large tables in memory.
		result := [][]any{}
		for len(result) < 2 && rows.Next() {
			row, err := rows.SliceScan()
			if err != nil {
				break
			}
			result = append(result, row)
		}
		_ = rows.Close()
		cancel()

		schedCols, scheduleType, isSchedule, schedErr := getScheduleColumn(app, colTypes, result)
		if schedErr != nil {
			return nil, "", schedErr
		}
		if isSchedule {
			reloadValue, isInit, timeErr := getScheduleTimeWithErr(schedCols, result)
			if timeErr != nil {
				return nil, "", timeErr
			}
			if isInit {
				return nil, "init", nil
			}
			if reloadValue <= 0 {
				return nil, scheduleType, nil
			}
			nextRunAt := time.UnixMilli(reloadValue)
			return &nextRunAt, scheduleType, nil
		}
	}

	return nil, "single", nil
}

func scheduleAndTrackNextTaskRun(app *App, ctx context.Context, taskID string, content string) {
	if app.NoTasks {
		return
	}
	unscheduleTask(app, taskID)
	nextRunAt, scheduleType, err := getNextTaskRun(app, ctx, content)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error getting next task run", slog.Any("error", err), slog.String("task", taskID))
	}

	if scheduleType == "init" {
		app.Logger.WithGroup("tasks").Debug("Running init task immediately", slog.String("task", taskID))
		// set next_run_type = 'init' in DB so it runs on startup
		_, err = app.Sqlite.ExecContext(
			ctx,
			`INSERT INTO task_runs
			(task_id, next_run_type)
			VALUES ($1, $2)
			ON CONFLICT(task_id) DO UPDATE SET next_run_at = NULL, next_run_type = $2`,
			taskID,
			"init",
		)
		if err != nil {
			app.Logger.WithGroup("tasks").Error("Error inserting init task into DB", slog.Any("error", err), slog.String("task", taskID))
		}

		go func() {
			runResult, err := RunTask(app, ctx, content)
			if err != nil {
				app.Logger.WithGroup("tasks").Error("Error running init task", slog.String("task", taskID), slog.Any("error", err))
			}
			var totalDuration time.Duration
			for _, queryResult := range runResult.Queries {
				totalDuration += time.Duration(queryResult.Duration) * time.Millisecond
			}
			trackTaskRun(app, ctx, TaskResultPayload{
				TaskID:        taskID,
				StartedAt:     time.UnixMilli(runResult.StartedAt),
				Success:       runResult.Success,
				TotalDuration: totalDuration,
				NextRunAt:     nil,
				NextRunType:   "init",
			})
		}()
		return
	}

	if nextRunAt == nil {
		_, err = app.Sqlite.ExecContext(
			ctx,
			`UPDATE task_runs SET next_run_at = NULL, next_run_type = 'single' WHERE task_id = $1`,
			taskID,
		)
		if err != nil {
			app.Logger.WithGroup("tasks").Error("Error clearing task schedule in DB", slog.Any("error", err), slog.String("task", taskID))
		}
		return
	}
	// schedule task
	scheduleTask(app, ctx, taskID, *nextRunAt, scheduleType)
	// set next_run_at in DB
	_, err = app.Sqlite.ExecContext(
		ctx,
		`INSERT INTO task_runs
		(task_id, next_run_at, next_run_type)
		VALUES ($1, $2, $3)
		ON CONFLICT(task_id) DO UPDATE SET next_run_at = $2, next_run_type = $3`,
		taskID,
		nextRunAt,
		scheduleType,
	)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error inserting next run time into DB", slog.Any("error", err), slog.String("task", taskID))
		return
	}
	app.Logger.WithGroup("tasks").Debug("Scheduled task", slog.String("task", taskID), slog.Time("next", *nextRunAt))
}

// Schedule a timer, then publish task to NATS.
// Uses task ID + run time as NATS MSG ID to deduplicate messages
// since we have all nodes publishing the same message.
// All nodes do the scheduling so nodes can come and go.
func scheduleTask(app *App, ctx context.Context, taskID string, runAt time.Time, runType string) {
	t := time.AfterFunc(time.Until(runAt), func() {
		if runType == "all" || runType == "init" {
			runAll(app, taskID, runAt)
			return
		}
		if runType != "single" {
			app.Logger.WithGroup("tasks").Warn("Invalid run type for task. Assuming single...", slog.String("task", taskID), slog.String("type", runType))
		}
		app.Logger.WithGroup("tasks").WithGroup("tasks").Debug("Dispatching task", slog.String("task", taskID))
		msgID := fmt.Sprintf("%s-%d", taskID, runAt.UnixMilli())
		subject := app.TasksSubjectPrefix + taskID
		// Send message to NATS
		_, err := app.JetStream.Publish(ctx, subject, []byte{}, jetstream.WithMsgID(msgID))
		if err != nil {
			// Expected message dedup error
			if !strings.Contains(err.Error(), "code=503 err_code=10077") {
				app.Logger.WithGroup("tasks").Error("failed to publish task run message", slog.Any("error", err), slog.String("subject", subject))
			}
		}
	})
	app.TaskTimers[taskID] = t
}

func unscheduleTask(app *App, taskID string) {
	if existingTimer, hasTimer := app.TaskTimers[taskID]; hasTimer {
		existingTimer.Stop()
		delete(app.TaskTimers, taskID)
	}
}

func (app *App) HandleTask(msg jetstream.Msg) {
	taskID := strings.TrimPrefix(msg.Subject(), app.TasksSubjectPrefix)
	msgID := msg.Headers().Get(jetstream.MsgIDHeader)
	app.Logger.WithGroup("tasks").Debug("Running task", slog.String("task", taskID), slog.String("type", "single"))
	ctx := ContextWithActor(context.Background(), &Actor{Type: ActorTask})
	task, err := GetTask(app, ctx, taskID)
	if err != nil {
		app.Logger.WithGroup("tasks").Warn("Cannot get task. Skipping.", slog.String("task", taskID), slog.Any("error", err))
		if err := msg.Ack(); err != nil {
			app.Logger.WithGroup("tasks").Error("Error ack message", slog.Any("error", err))
		}
		return
	}
	runResult, err := RunTask(app, ctx, task.Content)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error running task", slog.String("task", taskID), slog.Any("error", err))
	}
	// Ack even on error. Trying again next run.
	err = msg.Ack()
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error acking message", slog.Any("error", err))
		return
	}
	var nextRunAt *time.Time
	scheduleType := runResult.ScheduleType
	if scheduleType == "" {
		scheduleType = "single"
	}
	if runResult.NextRunAt == -1 {
		scheduleType = "init"
	} else if runResult.NextRunAt > 0 {
		t := time.UnixMilli(runResult.NextRunAt)
		nextRunAt = &t
	}
	var totalDuration time.Duration
	for _, queryResult := range runResult.Queries {
		totalDuration += time.Duration(queryResult.Duration) * time.Millisecond
	}
	err = publishTaskRunResult(app, ctx, msgID, TaskResultPayload{
		TaskID:        taskID,
		StartedAt:     time.UnixMilli(runResult.StartedAt),
		Success:       runResult.Success,
		TotalDuration: totalDuration,
		NextRunAt:     nextRunAt,
		NextRunType:   scheduleType,
	})
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error publishing task run result", slog.Any("error", err), slog.String("task", taskID))
		return
	}
}

func runAll(app *App, taskID string, runTime time.Time) {
	msgID := fmt.Sprintf("%s-%d", taskID, runTime.UnixMilli())
	app.Logger.WithGroup("tasks").Debug("Running task", slog.String("task", taskID), slog.String("type", "all"))
	ctx := ContextWithActor(context.Background(), &Actor{Type: ActorTask})
	task, err := GetTask(app, ctx, taskID)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error getting task", slog.String("task", taskID), slog.Any("error", err))
		return
	}
	runResult, err := RunTask(app, ctx, task.Content)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error running task", slog.String("task", taskID), slog.Any("error", err))
		return
	}
	var nextRunAt *time.Time
	scheduleType := runResult.ScheduleType
	if scheduleType == "" {
		scheduleType = "single"
	}
	if runResult.NextRunAt == -1 {
		scheduleType = "init"
	} else if runResult.NextRunAt > 0 {
		t := time.UnixMilli(runResult.NextRunAt)
		nextRunAt = &t
	}
	var totalDuration time.Duration
	for _, queryResult := range runResult.Queries {
		totalDuration += time.Duration(queryResult.Duration) * time.Millisecond
	}
	err = publishTaskRunResult(app, ctx, msgID, TaskResultPayload{
		TaskID:        taskID,
		StartedAt:     time.UnixMilli(runResult.StartedAt),
		Success:       runResult.Success,
		TotalDuration: totalDuration,
		NextRunAt:     nextRunAt,
		NextRunType:   scheduleType,
	})
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error publishing task run result", slog.Any("error", err), slog.String("task", taskID))
	}
}

func publishTaskRunResult(app *App, ctx context.Context, msgID string, result TaskResultPayload) error {
	payload, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("failed to marshal task result payload: %w", err)
	}
	_, err = app.JetStream.Publish(ctx, app.TaskResultsSubjectPrefix+result.TaskID, payload, jetstream.WithMsgID(msgID))
	if err != nil {
		return fmt.Errorf("failed to publish task result: %w", err)
	}
	return nil
}

func trackTaskRun(app *App, ctx context.Context, payload TaskResultPayload) {
	var nextRunSlogAttr slog.Attr
	var nextRunTypeSlogAttr slog.Attr
	if payload.NextRunAt != nil {
		nextRunSlogAttr = slog.Time("next_run", *payload.NextRunAt)
		nextRunTypeSlogAttr = slog.String("next_run_type", payload.NextRunType)
	}
	app.Logger.WithGroup("tasks").Debug(
		"Task Result",
		slog.String("task", payload.TaskID),
		slog.Time("started_at", payload.StartedAt),
		slog.Bool("success", payload.Success),
		slog.Duration("duration", payload.TotalDuration),
		nextRunSlogAttr,
		nextRunTypeSlogAttr,
	)
	_, err := app.Sqlite.ExecContext(
		ctx,
		`INSERT INTO task_runs
			(task_id, last_run_at, last_run_success, last_run_duration, next_run_at, next_run_type)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT(task_id) DO UPDATE SET
				last_run_at = $2,
				last_run_success = $3,
				last_run_duration = $4,
				next_run_at = $5,
				next_run_type = $6`,
		payload.TaskID,
		payload.StartedAt,
		payload.Success,
		payload.TotalDuration.Milliseconds(),
		payload.NextRunAt,
		payload.NextRunType,
	)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error saving task run", slog.Any("error", err), slog.String("task", payload.TaskID))
	}
}

func scheduleExistingTasks(app *App, ctx context.Context) error {
	// Load scheduled task runs from database
	// We use a CTE to calculate the depth and full path of each task to ensure correct execution order for init tasks.
	query := `WITH RECURSIVE folder_paths AS (
			SELECT id, name, CAST(name AS TEXT) as full_path, 0 as depth
			FROM folders
			WHERE parent_folder_id IS NULL
			UNION ALL
			SELECT f.id, f.name, fp.full_path || '/' || f.name, fp.depth + 1
			FROM folders f
			JOIN folder_paths fp ON f.parent_folder_id = fp.id
		)
		SELECT
			t.task_id,
			t.next_run_at,
			t.next_run_type,
			a.content,
			a.name as task_name,
			COALESCE(fp.full_path, '') as folder_path,
			COALESCE(fp.depth, -1) as depth
		FROM task_runs t
		JOIN apps a ON a.id = t.task_id
		LEFT JOIN folder_paths fp ON fp.id = a.folder_id
		WHERE a.type = 'task' AND (t.next_run_at IS NOT NULL OR t.next_run_type = 'init')
		ORDER BY
			CASE WHEN t.next_run_type = 'init' THEN 0 ELSE 1 END,
			depth ASC,
			folder_path ASC,
			task_name ASC`

	type taskRow struct {
		TaskID      string     `db:"task_id"`
		NextRunAt   *time.Time `db:"next_run_at"`
		NextRunType string     `db:"next_run_type"`
		Content     string     `db:"content"`
		TaskName    string     `db:"task_name"`
		FolderPath  string     `db:"folder_path"`
		Depth       int        `db:"depth"`
	}
	var tasks []taskRow
	err := app.Sqlite.SelectContext(ctx, &tasks, query)
	if err != nil {
		return fmt.Errorf("failed to query scheduled tasks: %w", err)
	}

	for _, r := range tasks {
		if r.NextRunType == "init" {
			app.Logger.WithGroup("tasks").Info("Running init task", slog.String("task", r.TaskID), slog.String("path", r.FolderPath+"/"+r.TaskName))
			runResult, err := RunTask(app, ctx, r.Content)
			if err != nil {
				app.Logger.WithGroup("tasks").Error("Error running init task", slog.String("task", r.TaskID), slog.Any("error", err))
			}
			var totalDuration time.Duration
			for _, queryResult := range runResult.Queries {
				totalDuration += time.Duration(queryResult.Duration) * time.Millisecond
			}
			trackTaskRun(app, ctx, TaskResultPayload{
				TaskID:        r.TaskID,
				StartedAt:     time.UnixMilli(runResult.StartedAt),
				Success:       runResult.Success,
				TotalDuration: totalDuration,
				NextRunAt:     nil,
				NextRunType:   "init",
			})
		} else if r.NextRunAt != nil {
			scheduleTask(app, ctx, r.TaskID, *r.NextRunAt, r.NextRunType)
		}
	}
	return nil
}

func (app *App) HandleTaskResult(msg jetstream.Msg) {
	var payload TaskResultPayload
	err := json.Unmarshal(msg.Data(), &payload)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error unmarshalling task result", slog.Any("error", err), slog.String("subject", msg.Subject()))
		if err := msg.Nak(); err != nil {
			app.Logger.WithGroup("tasks").Error("Error nack message", slog.Any("error", err))
		}
		return
	}
	meta, err := msg.Metadata()
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error getting message metadata", slog.Any("error", err))
		return
	}
	unscheduleTask(app, payload.TaskID)
	ctx := ContextWithActor(context.Background(), &Actor{Type: ActorTask})
	// Get task just to verify task still exists
	_, err = GetTask(app, ctx, payload.TaskID)
	if err != nil {
		app.Logger.WithGroup("tasks").Warn("Task not found. Skipping.", slog.String("task", payload.TaskID), slog.Any("error", err))
	} else {
		if payload.NextRunAt != nil && payload.NextRunType != "init" {
			scheduleTask(app, ctx, payload.TaskID, *payload.NextRunAt, payload.NextRunType)
		}
		trackTaskRun(app, ctx, payload)
	}
	err = trackConsumerState(app, INTERNAL_TASK_RESULTS_CONSUMER_NAME, meta.Sequence.Stream)
	if err != nil {
		app.Logger.WithGroup("tasks").Warn("Error tracking consumer state", slog.Any("error", err))
	}
	if err := msg.Ack(); err != nil {
		app.Logger.WithGroup("tasks").Error("Error acking message", slog.Any("error", err), slog.String("subject", msg.Subject()))
		return
	}
}

func ManualTaskRun(app *App, ctx context.Context, content string) (TaskResult, error) {
	if app.NoTasks {
		return TaskResult{}, fmt.Errorf("tasks are disabled")
	}
	if app.NoCustomSQL {
		return TaskResult{}, fmt.Errorf("custom SQL is disabled")
	}
	if app.NoEdit {
		return TaskResult{}, fmt.Errorf("editing is disabled")
	}
	_, scheduleType, err := getNextTaskRun(app, ctx, content)
	if err != nil {
		return TaskResult{}, fmt.Errorf("failed to get next task run: %w", err)
	}
	if scheduleType == "all" || scheduleType == "init" {
		broadcastManualTask(app, content)
	}
	return RunTask(app, ctx, content)
}

func broadcastManualTask(app *App, content string) {
	payload, err := json.Marshal(BroadCastPayload{
		// The ID is used to identify the current node but we regenerate it every time the node restarts. This is fine since broadcasts are not presistent.
		NodeID:  app.NodeID,
		Content: content,
	})
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error marshalling broadcast payload", slog.Any("error", err))
		return
	}
	err = app.NATSConn.Publish(app.TaskBroadcastSubject, payload)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error publishing task broadcast", slog.Any("error", err), slog.String("subject", app.TaskBroadcastSubject))
		return
	}
}

func (app *App) HandleTaskBroadcast(msg *nats.Msg) {
	if app.NoTasks || app.NoEdit || app.NoCustomSQL {
		return
	}
	var payload BroadCastPayload
	err := json.Unmarshal(msg.Data, &payload)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error unmarshalling task broadcast", slog.Any("error", err), slog.String("subject", msg.Subject))
		return
	}
	if payload.NodeID == app.NodeID {
		return
	}
	app.Logger.WithGroup("tasks").Debug("Running broadcasted task", slog.String("origin", payload.NodeID))
	ctx := ContextWithActor(context.Background(), &Actor{Type: ActorTask})
	_, err = RunTask(app, ctx, payload.Content)
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error running broadcasted task", slog.Any("error", err))
		return
	}
}
