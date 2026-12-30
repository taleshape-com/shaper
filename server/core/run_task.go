// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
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
	StartedAt        int64             `json:"startedAt"`
	NextRunAt        int64             `json:"nextRunAt,omitempty"`
	Success          bool              `json:"success"`
	TotalQueries     int               `json:"totalQueries"`
	ScheduleType     string            `json:"scheduleType,omitempty"`
	UsesLegacySyntax bool              `json:"usesLegacySyntax,omitempty"`
	Queries          []TaskQueryResult `json:"queries"`
}

func validateScheduleColumn(parsedCols []parsedColumn, rows Rows) ([]parsedColumn, string, bool, error) {
	scheduleType := "single"
	col, _ := findParsedColumnByTag(parsedCols, "SCHEDULE")
	if col == nil {
		col, _ = findParsedColumnByTag(parsedCols, "SCHEDULE_ALL")
		if col == nil {
			return parsedCols, "", false, nil
		}
		scheduleType = "all"
	}
	if len(parsedCols) != 1 || len(rows) > 1 {
		if col.FromColName {
			return nil, "", false, fmt.Errorf("invalid #schedule query: must return a single column and at most one row")
		}
		return parsedCols, scheduleType, false, nil
	}
	if _, err := validateParsedColumns(parsedCols, rows); err != nil {
		return nil, "", false, err
	}
	return parsedCols, scheduleType, true, nil
}

func getScheduleColumn(app *App, columns []*sql.ColumnType, rows Rows) ([]parsedColumn, string, bool, error) {
	parsedCols, err := parseTaskColumns(columns, app.allowTypeTagSyntax())
	if err != nil {
		return nil, "", false, err
	}
	return validateScheduleColumn(parsedCols, rows)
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

func executeTaskOnDB(app *App, ctx context.Context, db *sqlx.DB, content string) (TaskResult, error) {
	result := TaskResult{
		StartedAt: time.Now().UnixMilli(),
		Queries:   []TaskQueryResult{},
	}

	if app.allowTypeTagSyntax() && ContainsLegacyTypeTagSyntax(content) {
		result.UsesLegacySyntax = true
	}

	cleanContent := util.StripSQLComments(content)
	sqls, err := util.SplitSQLQueries(cleanContent)
	if err != nil {
		return result, err
	}
	result.TotalQueries = len(sqls)

	conn, err := db.Connx(ctx)
	if err != nil {
		return result, fmt.Errorf("Error getting conn: %v", err)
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
			return result, fmt.Errorf("Error starting transaction: %v", err)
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
			errorMessage := err.Error()
			queryResult.Error = &errorMessage
			success = false
			result.Queries = append(result.Queries, queryResult)
			break // Stop executing remaining queries on error
		}

		colTypes, err := rows.ColumnTypes()
		if err != nil {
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

		for rows.Next() {
			row, err := rows.SliceScan()
			if err != nil {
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
		if err := rows.Err(); err != nil {
			errorMessage := err.Error()
			queryResult.Error = &errorMessage
			success = false
		}

		// Check for early termination: single row, single column, boolean false
		if len(queryResult.ResultRows) == 1 && len(queryResult.ResultRows[0]) == 1 {
			if boolVal, ok := queryResult.ResultRows[0][0].(bool); ok && !boolVal {
				queryResult.StopExecution = true
			}
		}

		schedCols, scheduleType, isSchedule, schedErr := getScheduleColumn(app, colTypes, queryResult.ResultRows)
		if hasLegacyTypeTagColumns(schedCols) {
			result.UsesLegacySyntax = true
		}
		if schedErr != nil {
			errMsg := schedErr.Error()
			queryResult.Error = &errMsg
			success = false
			result.Queries = append(result.Queries, queryResult)
		} else if isSchedule {
			if result.ScheduleType != "" {
				errMsg := "Multiple SCHEDULE queries in task"
				queryResult.Error = &errMsg
				success = false
				result.Queries = append(result.Queries, queryResult)
			} else {
				timeVal, isInit, timeErr := getScheduleTimeWithErr(schedCols, queryResult.ResultRows)
				if timeErr != nil {
					errMsg := timeErr.Error()
					queryResult.Error = &errMsg
					success = false
					result.Queries = append(result.Queries, queryResult)
				} else {
					if isInit {
						scheduleType = "all"
						result.NextRunAt = -1
					} else if timeVal > 0 {
						result.NextRunAt = timeVal
					}
					result.ScheduleType = scheduleType
					result.TotalQueries = len(sqls) - 1
				}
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
				return result, fmt.Errorf("Error committing transaction: %v", err)
			}
		}
		result.Success = true
	} else {
		if useTx {
			if err := tx.Rollback(); err != nil {
				return result, fmt.Errorf("Error rolling back transaction: %v", err)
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
		return TaskResult{}, fmt.Errorf("Error getting DB: %v", err)
	}
	defer cleanup()

	return executeTaskOnDB(app, ctx, db, content)
}
