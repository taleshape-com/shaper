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

	"github.com/jmoiron/sqlx"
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
			WHERE fp.depth < 256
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
			COALESCE(fp.depth, -1) ASC,
			COALESCE(fp.full_path, '') ASC,
			a.name ASC`

	var tasks []InitTask
	err := app.Sqlite.SelectContext(ctx, &tasks, query)
	return tasks, err
}

// Session-local setup statements that may precede a SCHEDULE query without
// causing persistent database side effects when evaluating the next run time.
var scheduleSetupSQLStatements = [][]string{
	{"USE"},
	{"SET", "VARIABLE"},
	{"RESET", "VARIABLE"},
	{"CREATE", "TEMPORARY", "TABLE"},
	{"CREATE", "TEMPORARY", "VIEW"},
	{"CREATE", "TEMP", "TABLE"},
	{"CREATE", "TEMP", "VIEW"},
	{"CREATE", "OR", "REPLACE", "TEMPORARY", "TABLE"},
	{"CREATE", "OR", "REPLACE", "TEMPORARY", "VIEW"},
	{"CREATE", "OR", "REPLACE", "TEMP", "TABLE"},
	{"CREATE", "OR", "REPLACE", "TEMP", "VIEW"},
	{"CREATE", "TEMP", "MACRO"},
	{"CREATE", "TEMP", "FUNCTION"},
	{"CREATE", "TEMPORARY", "MACRO"},
	{"CREATE", "TEMPORARY", "FUNCTION"},
	{"CREATE", "OR", "REPLACE", "TEMP", "MACRO"},
	{"CREATE", "OR", "REPLACE", "TEMP", "FUNCTION"},
	{"CREATE", "OR", "REPLACE", "TEMPORARY", "MACRO"},
	{"CREATE", "OR", "REPLACE", "TEMPORARY", "FUNCTION"},
}

func isScheduleSetupStatement(sqlString string) bool {
	upper := strings.ToUpper(strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sqlString)))
	for _, stmt := range scheduleSetupSQLStatements {
		if matchesPrefix(upper, stmt) {
			return true
		}
	}
	return false
}

// extractSetVariableName extracts the variable name from a SET VARIABLE statement,
// supporting both unquoted and double-quoted identifiers.
func extractSetVariableName(sqlString string) (string, bool) {
	trimmed := strings.TrimSpace(sqlString)
	upper := strings.ToUpper(trimmed)
	if !matchesPrefix(upper, []string{"SET", "VARIABLE"}) {
		return "", false
	}
	rest := strings.TrimSpace(trimmed[len("SET"):])
	rest = strings.TrimSpace(rest[len("VARIABLE"):])
	name, _, err := readToken(rest)
	if err != nil || name == "" {
		return "", false
	}
	return name, true
}

func isScheduleQueryStart(sqlString string) bool {
	trimmed := strings.TrimSpace(sqlString)
	upper := strings.ToUpper(trimmed)
	if matchesPrefix(upper, []string{"SELECT"}) ||
		matchesPrefix(upper, []string{"FROM"}) ||
		matchesPrefix(upper, []string{"VALUES"}) {
		return true
	}
	if matchesPrefix(upper, []string{"WITH"}) {
		remaining, _, err := splitWithStatement(trimmed)
		if err != nil {
			return false
		}
		return isScheduleQueryStart(remaining)
	}
	if strings.HasPrefix(trimmed, "(") {
		inner, _, err := splitParenthesized(trimmed)
		if err != nil {
			return false
		}
		return isScheduleQueryStart(inner)
	}
	return false
}

func isScheduleQueryCandidate(sqlString string) bool {
	trimmed := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sqlString))
	strippedUpper := strings.ToUpper(stripStringsAndComments(trimmed))
	if !strings.Contains(strippedUpper, "SCHEDULE") {
		return false
	}
	if isTransactionControlStatement(trimmed) {
		return false
	}
	return isScheduleQueryStart(trimmed)
}

// isSafeScheduleProbe ensures getNextTaskRun never executes mutating SQL or side-effecting
// functions while probing candidate SCHEDULE queries prior to backend validation.
func isSafeScheduleProbe(app *App, sqlString string) bool {
	norm := util.NormalizeSQLUnicodeSpaces(sqlString)
	if _, isWrite := extractWriteTarget(norm); isWrite {
		return false
	}
	lower := strings.ToLower(stripStringsAndComments(norm))
	for _, fn := range disallowedDashboardFunctions {
		if matchesFunctionCall(lower, fn) {
			return false
		}
	}
	for _, fn := range pgSessionVarsDisallowedFunctions {
		if matchesFunctionCall(lower, fn) {
			return false
		}
	}
	if app != nil {
		for _, fn := range app.BlockedDuckDBFunctions {
			normalized := strings.ToLower(strings.TrimSpace(fn))
			if normalized != "" && matchesFunctionCall(lower, normalized) {
				return false
			}
		}
	}
	if app != nil && app.IsPostgres() {
		for _, fn := range postgresDisallowedTaskFunctions {
			if matchesFunctionCall(lower, fn) {
				return false
			}
		}
		if err := checkPostgresStateSchemaAccess(app, context.Background(), norm, nil); err != nil {
			return false
		}
	}
	return true
}

func execTxStatement(ctx context.Context, tx *sqlx.Tx, sqlString string) error {
	// Use QueryxContext consistently with executeTaskOnDB (tasks intentionally
	// execute validated user-authored DuckDB SQL).
	rows, err := tx.QueryxContext(ctx, sqlString)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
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

	lastCandidateIdx := -1
	for i, sqlString := range sqls {
		if isScheduleQueryCandidate(sqlString) {
			lastCandidateIdx = i
		}
	}

	if lastCandidateIdx == -1 {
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

	probeTimeout := 5 * time.Second
	if app.QueryTimeout > 0 && app.QueryTimeout < probeTimeout {
		probeTimeout = app.QueryTimeout
	}

	varPrefix, _ := buildVarPrefix(app, nil, nil)

	var appliedSetups []string
	definedVars := make(map[string]bool)
	usedSchemaSwitch := false

	var tx *sqlx.Tx
	startTx := func() error {
		var err error
		tx, err = conn.BeginTxx(ctx, nil)
		if err != nil {
			return fmt.Errorf("failed to begin transaction: %w", err)
		}
		if varPrefix != "" {
			if _, err := tx.ExecContext(ctx, varPrefix); err != nil {
				_ = tx.Rollback()
				tx = nil
				return fmt.Errorf("failed to initialize session: %w", err)
			}
		}
		return nil
	}
	recoverTx := func() error {
		if tx != nil {
			_ = tx.Rollback()
			tx = nil
		}
		if err := startTx(); err != nil {
			return err
		}
		for _, setupSQL := range appliedSetups {
			if err := execTxStatement(ctx, tx, setupSQL); err != nil {
				return fmt.Errorf("failed to replay setup statement during schedule detection: %w", err)
			}
		}
		return nil
	}

	if err := startTx(); err != nil {
		return nil, "", err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
		// Use a fresh context for session cleanup so pooled connections are reset
		// even if the caller's ctx was cancelled or timed out.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for varName := range definedVars {
			_, _ = conn.ExecContext(cleanupCtx, fmt.Sprintf(`RESET VARIABLE "%s";`, util.EscapeSQLIdentifier(varName)))
		}
		if usedSchemaSwitch {
			if varPrefix != "" {
				_, _ = conn.ExecContext(cleanupCtx, varPrefix)
			} else {
				_, _ = conn.ExecContext(cleanupCtx, "RESET search_path;")
			}
		}
	}()

	evalSQLs := sqls[:lastCandidateIdx+1]
	var lastCandidateErr error
	for i, sqlString := range evalSQLs {
		sqlString = strings.TrimSpace(sqlString)
		if sqlString == "" {
			continue
		}

		isSetup := isScheduleSetupStatement(sqlString)
		isCandidate := isScheduleQueryCandidate(sqlString)
		if !isSetup && !isCandidate {
			continue
		}
		if err := ValidateTaskStatement(app, sqlString); err != nil {
			return nil, "", err
		}
		if err := checkPostgresStateSchemaAccess(app, ctx, sqlString, nil); err != nil {
			return nil, "", err
		}
		if !isSafeScheduleProbe(app, sqlString) {
			continue
		}
		if isSetup {
			setupCtx, cancelSetup := context.WithTimeout(ctx, probeTimeout)
			setupErr := execTxStatement(setupCtx, tx, sqlString)
			cancelSetup()
			if setupErr != nil {
				if app.Logger != nil {
					app.Logger.WithGroup("tasks").Debug("Setup statement failed during schedule detection", slog.Any("error", setupErr))
				}
				if i < len(evalSQLs)-1 {
					if recErr := recoverTx(); recErr != nil {
						return nil, "", recErr
					}
				}
			} else {
				appliedSetups = append(appliedSetups, sqlString)
				if varName, ok := extractSetVariableName(sqlString); ok {
					definedVars[varName] = true
				}
				if matchesPrefix(strings.ToUpper(sqlString), []string{"USE"}) {
					usedSchemaSwitch = true
				}
			}
			continue
		}

		probeCtx, cancelProbe := context.WithTimeout(ctx, probeTimeout)
		rows, err := tx.QueryxContext(probeCtx, sqlString)
		if err != nil {
			cancelProbe()
			lastCandidateErr = err
			if i < len(evalSQLs)-1 {
				if recErr := recoverTx(); recErr != nil {
					return nil, "", recErr
				}
			}
			continue
		}

		colTypes, err := rows.ColumnTypes()
		if err != nil {
			rows.Close()
			cancelProbe()
			lastCandidateErr = err
			if i < len(evalSQLs)-1 {
				if recErr := recoverTx(); recErr != nil {
					return nil, "", recErr
				}
			}
			continue
		}

		// Skip scanning rows unless the query actually returns a single SCHEDULE/SCHEDULE_ALL column.
		col, _ := findColumnByTag(colTypes, "SCHEDULE")
		if col == nil {
			col, _ = findColumnByTag(colTypes, "SCHEDULE_ALL")
		}
		if col == nil || len(colTypes) != 1 {
			rows.Close()
			cancelProbe()
			continue
		}

		// Only at most 1 row is valid for a SCHEDULE query; cap scanning at 2 rows.
		result := [][]any{}
		var scanErr error
		for rows.Next() {
			row, err := rows.SliceScan()
			if err != nil {
				scanErr = err
				break
			}
			result = append(result, row)
			// getScheduleColumn only distinguishes 0, 1, or >1 rows; cap scanning at 2 rows.
			if len(result) > 1 {
				break
			}
		}
		rowsErr := rows.Err()
		rows.Close()
		cancelProbe()
		if scanErr != nil {
			lastCandidateErr = scanErr
			if i < len(evalSQLs)-1 {
				if recErr := recoverTx(); recErr != nil {
					return nil, "", recErr
				}
			}
			continue
		}
		if rowsErr != nil {
			lastCandidateErr = rowsErr
			if i < len(evalSQLs)-1 {
				if recErr := recoverTx(); recErr != nil {
					return nil, "", recErr
				}
			}
			continue
		}

		scheduleType, isSchedule := getScheduleColumn(colTypes, result)
		if isSchedule {
			reloadValue := getScheduleTime(result)
			if reloadValue == -1 {
				return nil, "init", nil
			}
			if reloadValue <= 0 {
				return nil, scheduleType, nil
			}
			nextRunAt := time.UnixMilli(reloadValue).UTC()
			return &nextRunAt, scheduleType, nil
		}
	}

	if lastCandidateErr != nil {
		return nil, "single", fmt.Errorf("failed to evaluate schedule query: %w", lastCandidateErr)
	}

	return nil, "single", nil
}

func resolveNextTaskRun(app *App, ctx context.Context, taskID string, content string, runResult TaskResult) (*time.Time, string) {
	if runResult.ScheduleType != "" {
		if runResult.NextRunAt == -1 {
			return nil, "init"
		}
		if runResult.NextRunAt > 0 {
			t := time.UnixMilli(runResult.NextRunAt).UTC()
			return &t, runResult.ScheduleType
		}
		// Schedule query ran and returned NULL / no next run
		return nil, runResult.ScheduleType
	}

	// Schedule query was not reached during execution (e.g. an earlier statement
	// failed or returned false for early termination). Fall back to evaluating
	// the schedule query so the task does not lose its schedule.
	nextRunAt, scheduleType, err := getNextTaskRun(app, ctx, content)
	if err != nil {
		if app.Logger != nil {
			app.Logger.WithGroup("tasks").Error("Error getting next task run after task execution", slog.String("task", taskID), slog.Any("error", err))
		}
		return nil, "single"
	}
	if scheduleType == "" {
		scheduleType = "single"
	}
	return nextRunAt, scheduleType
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
		if !IsPostgresDB(app.Sqlite) {
			rt := app.rt()
			rt.sqliteWriteMu.Lock()
			_, err = app.Sqlite.ExecContext(
				ctx,
				`INSERT INTO task_runs
				(task_id, next_run_type, locked_until, locked_by)
				VALUES ($1, $2, NULL, NULL)
				ON CONFLICT(task_id) DO UPDATE SET next_run_at = NULL, next_run_type = $2, locked_until = NULL, locked_by = NULL`,
				taskID,
				"init",
			)
			rt.sqliteWriteMu.Unlock()
		} else {
			_, err = app.Sqlite.ExecContext(
				ctx,
				`INSERT INTO task_runs
				(task_id, next_run_type, locked_until, locked_by)
				VALUES ($1, $2, NULL, NULL)
				ON CONFLICT(task_id) DO UPDATE SET next_run_at = NULL, next_run_type = $2, locked_until = NULL, locked_by = NULL`,
				taskID,
				"init",
			)
		}
		if err != nil {
			app.Logger.WithGroup("tasks").Error("Error inserting init task into DB", slog.Any("error", err), slog.String("task", taskID))
		}

		runInitTaskAsync(app, ctx, taskID, content)
		return
	}

	if nextRunAt == nil {
		if !IsPostgresDB(app.Sqlite) {
			rt := app.rt()
			rt.sqliteWriteMu.Lock()
			_, err = app.Sqlite.ExecContext(
				ctx,
				`INSERT INTO task_runs (task_id, next_run_at, next_run_type, locked_until, locked_by)
				 VALUES ($1, NULL, 'single', NULL, NULL)
				 ON CONFLICT(task_id) DO UPDATE SET next_run_at = NULL, next_run_type = 'single', locked_until = NULL, locked_by = NULL`,
				taskID,
			)
			rt.sqliteWriteMu.Unlock()
		} else {
			_, err = app.Sqlite.ExecContext(
				ctx,
				`INSERT INTO task_runs (task_id, next_run_at, next_run_type, locked_until, locked_by)
				 VALUES ($1, NULL, 'single', NULL, NULL)
				 ON CONFLICT(task_id) DO UPDATE SET next_run_at = NULL, next_run_type = 'single', locked_until = NULL, locked_by = NULL`,
				taskID,
			)
		}
		if err != nil {
			app.Logger.WithGroup("tasks").Error("Error clearing task schedule in DB", slog.Any("error", err), slog.String("task", taskID))
		}
		return
	}
	// In NATS mode, schedule local timer; in direct DB mode, the DB scheduler polls task_runs.
	if app.IsNATSMode() {
		scheduleTask(app, ctx, taskID, *nextRunAt, scheduleType)
	}
	// set next_run_at in DB
	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		_, err = app.Sqlite.ExecContext(
			ctx,
			`INSERT INTO task_runs
			(task_id, next_run_at, next_run_type, locked_until, locked_by)
			VALUES ($1, $2, $3, NULL, NULL)
			ON CONFLICT(task_id) DO UPDATE SET next_run_at = $2, next_run_type = $3, locked_until = NULL, locked_by = NULL`,
			taskID,
			nextRunAt.UTC(),
			scheduleType,
		)
		rt.sqliteWriteMu.Unlock()
	} else {
		_, err = app.Sqlite.ExecContext(
			ctx,
			`INSERT INTO task_runs
			(task_id, next_run_at, next_run_type, locked_until, locked_by)
			VALUES ($1, $2, $3, NULL, NULL)
			ON CONFLICT(task_id) DO UPDATE SET next_run_at = $2, next_run_type = $3, locked_until = NULL, locked_by = NULL`,
			taskID,
			nextRunAt.UTC(),
			scheduleType,
		)
	}
	if err != nil {
		app.Logger.WithGroup("tasks").Error("Error inserting next run time into DB", slog.Any("error", err), slog.String("task", taskID))
		return
	}
	app.Logger.WithGroup("tasks").Debug("Scheduled task", slog.String("task", taskID), slog.Time("next", *nextRunAt))
}

func runInitTaskAsync(app *App, ctx context.Context, taskID string, content string) {
	rt := app.rt()
	runCtx := ContextWithActor(app.backgroundContext(), ActorFromContext(ctx))
	rt.bgWG.Add(1)
	go func() {
		defer rt.bgWG.Done()
		runResult, err := RunTask(app, runCtx, content)
		if err != nil {
			app.Logger.WithGroup("tasks").Error("Error running init task", slog.String("task", taskID), slog.Any("error", err))
		}
		var totalDuration time.Duration
		for _, queryResult := range runResult.Queries {
			totalDuration += time.Duration(queryResult.Duration) * time.Millisecond
		}
		// Conditional UPDATE so a deleted task is not resurrected and a task switched away from init is not clobbered.
		updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if !IsPostgresDB(app.Sqlite) {
			rt.sqliteWriteMu.Lock()
			defer rt.sqliteWriteMu.Unlock()
		}
		_, execErr := app.Sqlite.ExecContext(
			updateCtx,
			`UPDATE task_runs
			 SET last_run_at = $1, last_run_success = $2, last_run_duration = $3
			 WHERE task_id = $4 AND next_run_type = 'init'`,
			time.UnixMilli(runResult.StartedAt).UTC(),
			runResult.Success,
			totalDuration.Milliseconds(),
			taskID,
		)
		if execErr != nil {
			app.Logger.WithGroup("tasks").Error("Error saving init task run", slog.Any("error", execErr), slog.String("task", taskID))
		}
	}()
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
	rt := app.rt()
	rt.taskTimersMu.Lock()
	if app.TaskTimers == nil {
		app.TaskTimers = make(map[string]*time.Timer)
	}
	if prev, ok := app.TaskTimers[taskID]; ok {
		prev.Stop()
	}
	app.TaskTimers[taskID] = t
	rt.taskTimersMu.Unlock()
}

func unscheduleTask(app *App, taskID string) {
	if !app.IsNATSMode() {
		return
	}
	rt := app.rt()
	rt.taskTimersMu.Lock()
	if existingTimer, hasTimer := app.TaskTimers[taskID]; hasTimer {
		existingTimer.Stop()
		delete(app.TaskTimers, taskID)
	}
	rt.taskTimersMu.Unlock()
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
	nextRunAt, scheduleType := resolveNextTaskRun(app, ctx, taskID, task.Content, runResult)
	var totalDuration time.Duration
	for _, queryResult := range runResult.Queries {
		totalDuration += time.Duration(queryResult.Duration) * time.Millisecond
	}
	startedAt := time.UnixMilli(runResult.StartedAt)
	if runResult.StartedAt == 0 {
		startedAt = time.Now()
	}
	err = publishTaskRunResult(app, ctx, msgID, TaskResultPayload{
		TaskID:        taskID,
		StartedAt:     startedAt.UTC(),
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
	}
	nextRunAt, scheduleType := resolveNextTaskRun(app, ctx, taskID, task.Content, runResult)
	var totalDuration time.Duration
	for _, queryResult := range runResult.Queries {
		totalDuration += time.Duration(queryResult.Duration) * time.Millisecond
	}
	startedAt := time.UnixMilli(runResult.StartedAt)
	if runResult.StartedAt == 0 {
		startedAt = time.Now()
	}
	err = publishTaskRunResult(app, ctx, msgID, TaskResultPayload{
		TaskID:        taskID,
		StartedAt:     startedAt.UTC(),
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
	var nextRunAt *time.Time
	if payload.NextRunAt != nil {
		u := payload.NextRunAt.UTC()
		nextRunAt = &u
	}
	if !IsPostgresDB(app.Sqlite) {
		rt := app.rt()
		rt.sqliteWriteMu.Lock()
		defer rt.sqliteWriteMu.Unlock()
	}
	_, err := app.Sqlite.ExecContext(
		ctx,
		`INSERT INTO task_runs
			(task_id, last_run_at, last_run_success, last_run_duration, next_run_at, next_run_type, locked_until, locked_by)
			VALUES ($1, $2, $3, $4, $5, $6, NULL, NULL)
			ON CONFLICT(task_id) DO UPDATE SET
				last_run_at = $2,
				last_run_success = $3,
				last_run_duration = $4,
				next_run_at = $5,
				next_run_type = $6,
				locked_until = NULL,
				locked_by = NULL`,
		payload.TaskID,
		payload.StartedAt.UTC(),
		payload.Success,
		payload.TotalDuration.Milliseconds(),
		nextRunAt,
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
			WHERE fp.depth < 256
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
		if app.Logger != nil {
			app.Logger.WithGroup("tasks").Warn("Error getting next task run before manual execution", slog.Any("error", err))
		}
		scheduleType = "single"
	}
	if err := ValidateTaskContentForBackend(app, ctx, content, scheduleType); err != nil {
		return TaskResult{}, err
	}
	if err == nil && app.IsNATSMode() && (scheduleType == "all" || scheduleType == "init") {
		broadcastManualTask(app, content)
	}
	return runTaskValidated(app, ctx, content, scheduleType)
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
