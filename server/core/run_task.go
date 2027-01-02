// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"shaper/server/metrics"
	"shaper/server/util"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
)

type TaskQueryResult struct {
	SQL           string   `json:"sql"`
	Duration      int64    `json:"duration"`
	Error         *string  `json:"error,omitempty"`
	StopExecution bool     `json:"stopExecution,omitempty"`
	ResultColumns []string `json:"resultColumns"`
	ResultRows    [][]any  `json:"resultRows"`
}

type TaskResult struct {
	StartedAt    int64             `json:"startedAt"`
	NextRunAt    int64             `json:"nextRunAt,omitempty"`
	Success      bool              `json:"success"`
	TotalQueries int               `json:"totalQueries"`
	ScheduleType string            `json:"scheduleType,omitempty"`
	Queries      []TaskQueryResult `json:"queries"`
}

func getScheduleColumn(columns []*sql.ColumnType, rows Rows) (string, bool) {
	scheduleType := "single"
	col, _ := findColumnByTag(columns, "SCHEDULE")
	if col == nil {
		col, _ = findColumnByTag(columns, "SCHEDULE_ALL")
		if col == nil {
			return "", false
		}
		scheduleType = "all"
	}
	return scheduleType, (len(rows) == 0 || (len(rows) == 1 && len(rows[0]) == 1))
}

func needsNoTransaction(sql string) bool {
	upper := strings.ToUpper(strings.TrimSpace(sql))
	if strings.HasPrefix(upper, "ATTACH") || strings.HasPrefix(upper, "DETACH") {
		return true
	}
	if strings.HasPrefix(upper, "CREATE") && (strings.Contains(upper, "SECRET")) {
		// More precise check for CREATE SECRET
		parts := strings.Fields(upper)
		if len(parts) >= 2 && parts[0] == "CREATE" && parts[1] == "SECRET" {
			return true
		}
	}
	if strings.HasPrefix(upper, "INSTALL") || strings.HasPrefix(upper, "LOAD") || strings.HasPrefix(upper, "FORCE INSTALL") {
		return true
	}
	return false
}

var errTaskSQLSplit = errors.New("failed to split task SQL")

func executeTaskOnDB(app *App, ctx context.Context, db *sqlx.DB, content string) (TaskResult, error) {
	result := TaskResult{
		StartedAt: time.Now().UnixMilli(),
		Queries:   []TaskQueryResult{},
	}

	cleanContent := util.StripSQLComments(content)
	sqls, err := util.SplitSQLQueries(cleanContent)
	if err != nil {
		return result, fmt.Errorf("%w: %w", errTaskSQLSplit, err)
	}
	result.TotalQueries = len(sqls)

	conn, err := db.Connx(ctx)
	if err != nil {
		return result, fmt.Errorf("Error getting conn: %w", err)
	}
	defer conn.Close()

	// Detect if it contains transaction-breaking statements
	anyNoTx := false
	for _, s := range sqls {
		if needsNoTransaction(s) {
			anyNoTx = true
			break
		}
	}

	useTx := !anyNoTx
	app.Logger.Debug("executeTaskOnDB", slog.Bool("anyNoTx", anyNoTx), slog.Int("queries", len(sqls)))

	var tx *sqlx.Tx
	if useTx {
		tx, err = conn.BeginTxx(ctx, nil)
		if err != nil {
			return result, fmt.Errorf("Error starting transaction: %w", err)
		}
	}

	success := true
	for _, sqlString := range sqls {
		sqlString = strings.TrimSpace(sqlString)
		if sqlString == "" {
			continue
		}

		queryResult := TaskQueryResult{
			SQL:           sqlString,
			ResultColumns: []string{},
			ResultRows:    [][]any{},
		}

		if err := ValidateTaskStatement(app, sqlString); err != nil {
			errMsg := err.Error()
			queryResult.Error = &errMsg
			success = false
			result.Queries = append(result.Queries, queryResult)
			break
		}

		start := time.Now()

		varPrefix, _ := buildVarPrefix(app, nil, nil)
		fullSQL := varPrefix + sqlString

		var rows *sqlx.Rows
		if !useTx {
			rows, err = conn.QueryxContext(ctx, fullSQL)
		} else {
			rows, err = tx.QueryxContext(ctx, fullSQL)
		}
		duration := time.Since(start).Milliseconds()
		queryResult.Duration = duration

		if err != nil {
			metrics.RecordDBQuery(ctx, "task", "", time.Since(start), err)
			errorMessage := err.Error()
			queryResult.Error = &errorMessage
			success = false
			result.Queries = append(result.Queries, queryResult)
			break // Stop executing remaining queries on error
		}

		colTypes, err := rows.ColumnTypes()
		if err != nil {
			metrics.RecordDBQuery(ctx, "task", "", time.Since(start), err)
			errorMessage := err.Error()
			queryResult.Error = &errorMessage
			success = false
			result.Queries = append(result.Queries, queryResult)
			rows.Close()
			break
		}

		for _, col := range colTypes {
			queryResult.ResultColumns = append(queryResult.ResultColumns, col.Name())
		}

		var scanErr error
		for rows.Next() {
			row, err := rows.SliceScan()
			if err != nil {
				scanErr = err
				errorMessage := err.Error()
				queryResult.Error = &errorMessage
				success = false
				break
			}
			// Convert DuckDB maps to Go maps so they can be JSON serialized
			for i, val := range row {
				if duckMap, ok := val.(duckdb.Map); ok {
					goMap := make(map[string]any, len(duckMap))
					for k, v := range duckMap {
						if kStr, ok := k.(string); ok {
							goMap[kStr] = v
						}
					}
					row[i] = goMap
				}
			}

			queryResult.ResultRows = append(queryResult.ResultRows, row)
		}
		rows.Close()
		rowsErr := rows.Err()
		if rowsErr != nil {
			errorMessage := rowsErr.Error()
			queryResult.Error = &errorMessage
			success = false
		}
		if scanErr != nil {
			metrics.RecordDBQuery(ctx, "task", "", time.Since(start), scanErr)
		} else {
			metrics.RecordDBQuery(ctx, "task", "", time.Since(start), rowsErr)
		}

		// Check for early termination: single row, single column, boolean false
		if len(queryResult.ResultRows) == 1 && len(queryResult.ResultRows[0]) == 1 {
			if boolVal, ok := queryResult.ResultRows[0][0].(bool); ok && !boolVal {
				queryResult.StopExecution = true
			}
		}

		if scheduleType, isSchedule := getScheduleColumn(colTypes, queryResult.ResultRows); isSchedule {
			if result.ScheduleType != "" {
				errMsg := "Multiple SCHEDULE queries in task"
				queryResult.Error = &errMsg
				success = false
				result.Queries = append(result.Queries, queryResult)
			} else {
				timeVal := getScheduleTime(queryResult.ResultRows)
				if timeVal == -1 {
					scheduleType = "all"
				}
				result.NextRunAt = timeVal
				result.ScheduleType = scheduleType
				result.TotalQueries = len(sqls) - 1
			}
		} else {
			result.Queries = append(result.Queries, queryResult)
		}

		if !success || queryResult.StopExecution {
			break
		}
	}

	// If it was an init task, DuckDB doesn't mind 'init' in a transaction as long as no forbidden statements
	// (covered upfront by anyNoTx detection) are used.

	if success {
		if useTx {
			if err := tx.Commit(); err != nil {
				return result, fmt.Errorf("Error committing transaction: %w", err)
			}
		}
		result.Success = true
	} else {
		if useTx {
			if err := tx.Rollback(); err != nil {
				return result, fmt.Errorf("Error rolling back transaction: %w", err)
			}
		}
		result.Success = false
	}

	return result, nil
}

const skipInitTasksKey contextKey = "skipInitTasks"

func RunTask(app *App, ctx context.Context, content string) (TaskResult, error) {
	if app.NoTasks {
		return TaskResult{}, fmt.Errorf("tasks are disabled")
	}
	ctx = context.WithValue(ctx, skipInitTasksKey, true)
	db, cleanup, err := app.GetDuckDB(ctx)
	if err != nil {
		return TaskResult{}, fmt.Errorf("Error getting DB: %w", err)
	}
	defer cleanup()

	return executeTaskOnDB(app, ctx, db, content)
}

func classifyTaskErrorReason(ctx context.Context, res TaskResult, err error) string {
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return metrics.TaskReasonTimeout
		}
		if errors.Is(err, context.Canceled) {
			return metrics.TaskReasonCanceled
		}
		if errors.Is(err, errTaskSQLSplit) {
			return metrics.TaskReasonSQLError
		}
		return metrics.TaskReasonDBError
	}
	if ctx != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return metrics.TaskReasonTimeout
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return metrics.TaskReasonCanceled
		}
	}
	for i := len(res.Queries) - 1; i >= 0; i-- {
		if res.Queries[i].Error != nil {
			msg := *res.Queries[i].Error
			lower := strings.ToLower(msg)
			if strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timeout") {
				return metrics.TaskReasonTimeout
			}
			if strings.Contains(lower, "context canceled") || strings.Contains(lower, "interrupt") {
				return metrics.TaskReasonCanceled
			}
			if strings.Contains(lower, "multiple schedule queries") {
				return metrics.TaskReasonScheduleError
			}
			if strings.Contains(lower, "not allowed") || strings.Contains(lower, "disallowed") || strings.Contains(lower, "blocked") {
				return metrics.TaskReasonValidationError
			}
			return metrics.TaskReasonSQLError
		}
	}
	return metrics.TaskReasonUnknown
}

func recordTaskExecutionMetrics(ctx context.Context, taskID, taskName, runType string, start time.Time, res TaskResult, err error) {
	success := err == nil && res.Success
	var reason string
	if !success {
		reason = classifyTaskErrorReason(ctx, res, err)
	}
	metrics.RecordTaskRun(ctx, taskID, taskName, runType, time.Since(start), success, reason)
}
