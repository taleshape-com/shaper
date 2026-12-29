// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/url"
	"regexp"
	"shaper/server/util"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/xuri/excelize/v2"
)

// 1 day = 24 hours = 24 * 60 * 60 seconds = 24 * 60 * 60 * 1_000_000 micros
const MICROSECONDS_PER_DAY = 24.0 * 60.0 * 60.0 * 1_000_000.0

const EXCEL_INTERVAL_FORMAT = "[h]:mm:ss"

var excludedTypesRegex = regexp.MustCompile(`\b(LABEL|SUBTITLE|TOOLTIP|CLASS|LINK|LINK_NEWTAB|SECTION|TAB|TAB_END|XLINE|YLINE|DROPDOWN|DOWNLOAD_CSV|DOWNLOAD_XLSX|DOWNLOAD_JSON|DOWNLOAD_PDF|DATEPICKER|DATEPICKER_FROM|DATEPICKER_TO|PLACEHOLDER|INPUT|RELOAD|HEADER_IMAGE|FOOTER_LINK|CSS)\b`)

var excludedQuotedTags = []string{
	"LABEL", "SUBTITLE", "TOOLTIP", "CLASS", "LINK", "LINK_NEWTAB",
	"SECTION", "TAB", "TAB_END", "XLINE", "YLINE",
	"DROPDOWN", "DROPDOWN_MULTI",
	"DOWNLOAD_CSV", "DOWNLOAD_XLSX", "DOWNLOAD_JSON", "DOWNLOAD_PDF",
	"DATEPICKER", "DATEPICKER_FROM", "DATEPICKER_TO",
	"PLACEHOLDER", "INPUT", "RELOAD", "HEADER_IMAGE", "FOOTER_LINK", "CSS",
}

func isExcludedDownloadSQL(sqlString string, allowTypeTags bool) bool {
	if hasQuotedTag(sqlString, excludedQuotedTags...) {
		return true
	}
	if !allowTypeTags {
		return false
	}
	return excludedTypesRegex.MatchString(strings.ToUpper(sqlString))
}

func resolveDownloadQueryID(app *App, sqls []string, downloadType string) (int, error) {
	allowTypeTags := app.allowTypeTagSyntax()
	upperType := "DOWNLOAD_" + strings.ToUpper(downloadType)
	foundIndex := -1
	count := 0
	for i, s := range sqls {
		if hasQuotedTag(s, upperType) || (allowTypeTags && strings.Contains(strings.ToUpper(s), upperType)) {
			foundIndex = i
			count++
		}
	}
	if count == 1 {
		return foundIndex + 1, nil
	}

	foundIndex = -1
	count = 0
	for i, s := range sqls {
		if isSideEffect(app, s) {
			continue
		}
		if !isExcludedDownloadSQL(s, allowTypeTags) {
			foundIndex = i
			count++
		}
	}
	if count == 1 {
		return foundIndex, nil
	}

	if count == 0 {
		return -1, fmt.Errorf("could not find a matching query for %s download", strings.ToUpper(downloadType))
	}
	return -1, fmt.Errorf("found %d potential queries for %s download, please specify which one with query_id", count, strings.ToUpper(downloadType))
}

// prepareDownloadQuery resolves (when queryID == -1) and validates that the
// target query is reachable in the active dashboard execution path (respecting
// tabs, JWT variables, and hidden sections), preparing a DuckDB connection with
// all preceding temp tables and variables up to the target query.
func prepareDownloadQuery(
	app *App,
	ctx context.Context,
	dashboardID string,
	sqls []string,
	queryID int,
	downloadType string,
	params url.Values,
	variables map[string]any,
) (*sqlx.Conn, func(), string, string, string, error) {
	if queryID == -1 {
		// Fast path for single-statement dashboards (including DownloadSQL temporary dashboards):
		// avoid executing the target query twice or capping it with render limits during discovery.
		singleIdx := -1
		nonEmptyCount := 0
		for i, s := range sqls {
			if strings.TrimSpace(s) != "" {
				singleIdx = i
				nonEmptyCount++
			}
		}
		if nonEmptyCount == 1 {
			onlySQL := strings.TrimSpace(sqls[singleIdx])
			if !isSideEffect(app, onlySQL) && !isExcludedDownloadSQL(onlySQL, app.allowTypeTagSyntax()) {
				queryID = singleIdx
			}
		}
	}

	if queryID == -1 {
		discConn, discInPgTx, discCleanup, err := app.getDashboardConn(ctx, variables)
		if err != nil {
			return nil, nil, "", "", "", err
		}
		var activeDownloadTargets []int
		var activeContentQueries []int
		pendingDownloadType := ""
		var discExec *sqlExecRunner
		discHooks := sqlExecHooks{
			runQuery: func(queryIndex int, sqlString string, singleVars map[string]string, multiVars map[string][]string) (Rows, []*sql.ColumnType, error) {
				varPrefix, varCleanup := buildVarPrefixNoSearchPath(app, singleVars, multiVars)
				if varPrefix != "" {
					if _, err := discConn.ExecContext(ctx, varPrefix); err != nil {
						if varCleanup != "" {
							cCtx, cCancel := cleanupContext(ctx)
							_, _ = discConn.ExecContext(cCtx, varCleanup)
							cCancel()
						}
						return nil, nil, fmt.Errorf("Error setting vars in query %d: %w", queryIndex, err)
					}
				}
				rows, err := discConn.QueryxContext(ctx, sqlString+";")
				if varCleanup != "" {
					cCtx, cCancel := cleanupContext(ctx)
					_, cleanupErr := discConn.ExecContext(cCtx, varCleanup)
					cCancel()
					if cleanupErr != nil {
						if rows != nil {
							_ = rows.Close()
						}
						if err != nil {
							return nil, nil, fmt.Errorf("Error querying DB in query %d: %w", queryIndex, err)
						}
						return nil, nil, fmt.Errorf("Error cleaning up vars in query %d: %w", queryIndex, cleanupErr)
					}
				}
				if err != nil {
					return nil, nil, fmt.Errorf("Error querying DB in query %d: %w", queryIndex, err)
				}
				defer rows.Close()

				colTypes, err := rows.ColumnTypes()
				if err != nil {
					return nil, nil, err
				}
				// Control queries (TAB, DROPDOWN, DROPDOWN_MULTI) need their full option rows;
				// content queries only need column types (and at most 1 row for metadata checks)
				// during discovery so large downloadable queries are not rejected by render limits.
				needsAllRows := false
				if parsedCols, parseErr := parseColumns(colTypes, app.allowTypeTagSyntax()); parseErr == nil {
					needsAllRows = isTab(parsedCols)
					if !needsAllRows {
						for _, pc := range parsedCols {
							if pc.Canonical == "DROPDOWN" || pc.Canonical == "DROPDOWN_MULTI" {
								needsAllRows = true
								break
							}
						}
					}
				}
				if needsAllRows {
					return app.scanDashboardRows(ctx, rows, queryIndex, dashboardID)
				}
				// For non-control queries, inspect at most 1 row (for LABEL/SECTION/DOWNLOAD_* metadata)
				// without buffering the entire result set.
				if rows.Next() {
					row, err := rows.SliceScan()
					if err != nil {
						return nil, nil, err
					}
					if _, exceeded := estimateRowBytesBounded(row, app.downloadMaxBytes()); exceeded {
						return nil, nil, fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, app.downloadMaxBytes())
					}
					return Rows{row}, colTypes, nil
				}
				if err := rows.Err(); err != nil {
					return nil, nil, err
				}
				return Rows{}, colTypes, nil
			},
			onDownloadDataQuery: func(queryIndex int, _ string) {
				if pendingDownloadType == downloadType {
					activeDownloadTargets = append(activeDownloadTargets, queryIndex)
				}
				pendingDownloadType = ""
			},
			onRenderQuery: func(queryIndex int, _ string, cols []parsedColumn, queryRows Rows, rInfo renderInfo) (bool, error) {
				if rInfo.Download == "csv" || rInfo.Download == "xlsx" || rInfo.Download == "json" {
					pendingDownloadType = rInfo.Download
				} else if !isHeaderRenderType(rInfo.Type) && rInfo.Type != "placeholder" {
					activeContentQueries = append(activeContentQueries, queryIndex)
				}
				_, err := discExec.collectVarsForQuery(cols, queryRows, rInfo)
				return false, err
			},
		}
		discExec, err = newSQLExecRunner(app, ctx, discConn, dashboardID, sqls, params, variables, discHooks, discInPgTx)
		if err != nil {
			discCleanup()
			return nil, nil, "", "", "", err
		}
		if err := discExec.runRange(0, len(sqls), 0); err != nil {
			discCleanup()
			return nil, nil, "", "", "", err
		}
		discCleanup()

		if len(activeDownloadTargets) == 1 {
			queryID = activeDownloadTargets[0]
		} else if len(activeDownloadTargets) > 1 {
			return nil, nil, "", "", "", fmt.Errorf("found %d potential queries for %s download, please specify which one with query_id", len(activeDownloadTargets), strings.ToUpper(downloadType))
		} else if len(activeContentQueries) == 1 {
			queryID = activeContentQueries[0]
		} else if len(activeContentQueries) == 0 {
			return nil, nil, "", "", "", fmt.Errorf("could not find a matching query for %s download", strings.ToUpper(downloadType))
		} else {
			return nil, nil, "", "", "", fmt.Errorf("found %d potential queries for %s download, please specify which one with query_id", len(activeContentQueries), strings.ToUpper(downloadType))
		}
	}

	if len(sqls) <= queryID || queryID < 0 {
		return nil, nil, "", "", "", fmt.Errorf("dashboard '%s' has no query for query index: %d", dashboardID, queryID)
	}
	query := sqls[queryID]
	if err := checkDashboardStatement(app, queryID, query); err != nil {
		return nil, nil, "", "", "", err
	}

	conn, inPgTx, cleanup, err := app.getDashboardConn(ctx, variables)
	if err != nil {
		return nil, nil, "", "", "", err
	}
	if inPgTx && isTransactionControlStatement(query) {
		cleanup()
		return nil, nil, "", "", "", fmt.Errorf("disallowed SQL statement in query %d: transaction control statements are not allowed while PostgreSQL session variables are enabled", queryID+1)
	}

	targetReached := false
	var exec *sqlExecRunner
	hooks := sqlExecHooks{
		onBeforeQuery: func(queryIndex int, _ string) (bool, error) {
			if queryIndex == queryID {
				targetReached = true
				return true, nil
			}
			return false, nil
		},
		onRenderQuery: func(_ int, _ string, cols []parsedColumn, queryRows Rows, rInfo renderInfo) (bool, error) {
			_, err := exec.collectVarsForQuery(cols, queryRows, rInfo)
			return false, err
		},
	}

	exec, err = newSQLExecRunner(app, ctx, conn, dashboardID, sqls, params, variables, hooks, inPgTx)
	if err != nil {
		cleanup()
		return nil, nil, "", "", "", fmt.Errorf("failed to get variable prefix: %w", err)
	}
	if err := exec.runRange(0, len(sqls), 0); err != nil {
		cleanup()
		return nil, nil, "", "", "", fmt.Errorf("failed to get variable prefix: %w", err)
	}
	if !targetReached {
		cleanup()
		return nil, nil, "", "", "", fmt.Errorf("query %d is not active for the current dashboard parameters", queryID+1)
	}

	varPrefix, varCleanup := buildVarPrefixNoSearchPath(app, exec.singleVars, exec.multiVars)
	return conn, cleanup, varPrefix, varCleanup, query, nil
}

// Stream the result of a dashboard query as CSV file to client.
// Same as dashboard, it handles variables from JWT and from URL params.
func StreamQueryCSV(
	app *App,
	ctx context.Context,
	dashboardId string,
	params url.Values,
	queryID int,
	variables map[string]any,
	writer io.Writer,
) error {
	dashboard, err := GetDashboardInfo(app, ctx, dashboardId)
	if err != nil {
		return fmt.Errorf("error getting dashboard: %w", err)
	}
	ctx = context.WithValue(ctx, dashboardPathKey, dashboard.Path)
	cleanContent := util.StripSQLComments(dashboard.Content)
	sqls, err := util.SplitSQLQueries(cleanContent)
	if err != nil {
		return fmt.Errorf("failed to split SQL queries: %w", err)
	}

	dlCtx, cancel := withQueryTimeout(ctx, app.downloadTimeout())
	defer cancel()

	conn, cleanup, varPrefix, varCleanup, query, err := prepareDownloadQuery(app, dlCtx, dashboardId, sqls, queryID, "csv", params, variables)
	if err != nil {
		return wrapQueryTimeoutErr(dlCtx, ctx, err)
	}
	defer cleanup()
	defer func() {
		if varCleanup != "" {
			cCtx, cCancel := cleanupContext(ctx)
			defer cCancel()
			if _, cleanupErr := conn.ExecContext(cCtx, varCleanup); cleanupErr != nil && app != nil && app.Logger != nil {
				app.Logger.ErrorContext(ctx, "Error cleaning up vars", "error", cleanupErr)
			}
		}
	}()

	return StreamSQLToCSVWithConn(conn, withCSVStreamLimits(dlCtx, ctx, app.downloadMaxRows(), app.downloadMaxBytes()), varPrefix+query+";", writer)
}

// StreamSQLToCSV executes a single SQL query and streams the result as CSV.
func StreamSQLToCSV(
	app *App,
	ctx context.Context,
	sqlQuery string,
	writer io.Writer,
) error {
	if app.NoCustomSQL {
		return fmt.Errorf("custom SQL is disabled")
	}
	if err := ValidateDashboardStatement(app, sqlQuery); err != nil {
		return err
	}
	dlCtx, cancel := withQueryTimeout(ctx, app.downloadTimeout())
	defer cancel()

	db, cleanup, err := app.GetDuckDB(dlCtx)
	if err != nil {
		return fmt.Errorf("Error getting DB: %w", wrapQueryTimeoutErr(dlCtx, ctx, err))
	}
	defer cleanup()
	conn, err := db.Connx(dlCtx)
	if err != nil {
		return fmt.Errorf("Error getting conn: %w", wrapQueryTimeoutErr(dlCtx, ctx, err))
	}
	defer conn.Close()

	varPrefix, _ := buildVarPrefix(app, nil, nil)
	return StreamSQLToCSVWithConn(conn, withCSVStreamLimits(dlCtx, ctx, app.downloadMaxRows(), app.downloadMaxBytes()), varPrefix+sqlQuery, writer)
}

// Stream the result of a dashboard query as JSON file to client.
// Same as dashboard, it handles variables from JWT and from URL params.
func StreamQueryJSON(
	app *App,
	ctx context.Context,
	dashboardId string,
	params url.Values,
	queryID int,
	variables map[string]any,
	writer io.Writer,
) error {
	dashboard, err := GetDashboardInfo(app, ctx, dashboardId)
	if err != nil {
		return fmt.Errorf("error getting dashboard: %w", err)
	}
	ctx = context.WithValue(ctx, dashboardPathKey, dashboard.Path)
	cleanContent := util.StripSQLComments(dashboard.Content)
	sqls, err := util.SplitSQLQueries(cleanContent)
	if err != nil {
		return fmt.Errorf("failed to split SQL queries: %w", err)
	}

	dlCtx, cancel := withQueryTimeout(ctx, app.downloadTimeout())
	defer cancel()

	conn, cleanup, varPrefix, varCleanup, query, err := prepareDownloadQuery(app, dlCtx, dashboardId, sqls, queryID, "json", params, variables)
	if err != nil {
		return wrapQueryTimeoutErr(dlCtx, ctx, err)
	}
	defer cleanup()
	defer func() {
		if varCleanup != "" {
			cCtx, cCancel := cleanupContext(ctx)
			defer cCancel()
			if _, cleanupErr := conn.ExecContext(cCtx, varCleanup); cleanupErr != nil && app != nil && app.Logger != nil {
				app.Logger.ErrorContext(ctx, "Error cleaning up vars", "error", cleanupErr)
			}
		}
	}()

	return streamSQLToJSONWithConn(conn, dlCtx, ctx, varPrefix+query+";", writer, app.downloadMaxRows(), app.downloadMaxBytes())
}

// StreamSQLToJSON executes a single SQL query and streams the result as JSON.
func StreamSQLToJSON(
	app *App,
	ctx context.Context,
	sqlQuery string,
	writer io.Writer,
) error {
	if app.NoCustomSQL {
		return fmt.Errorf("custom SQL is disabled")
	}
	if err := ValidateDashboardStatement(app, sqlQuery); err != nil {
		return err
	}
	dlCtx, cancel := withQueryTimeout(ctx, app.downloadTimeout())
	defer cancel()

	db, cleanup, err := app.GetDuckDB(dlCtx)
	if err != nil {
		return fmt.Errorf("Error getting DB: %w", wrapQueryTimeoutErr(dlCtx, ctx, err))
	}
	defer cleanup()
	conn, err := db.Connx(dlCtx)
	if err != nil {
		return fmt.Errorf("Error getting conn: %w", wrapQueryTimeoutErr(dlCtx, ctx, err))
	}
	defer conn.Close()

	varPrefix, _ := buildVarPrefix(app, nil, nil)
	return streamSQLToJSONWithConn(conn, dlCtx, ctx, varPrefix+sqlQuery, writer, app.downloadMaxRows(), app.downloadMaxBytes())
}

// StreamSQLToJSONWithConn executes a single SQL query using an existing connection and streams the result as JSON.
func StreamSQLToJSONWithConn(
	conn *sqlx.Conn,
	ctx context.Context,
	sqlQuery string,
	writer io.Writer,
) error {
	dlCtx, cancel := withQueryTimeout(ctx, DefaultDownloadTimeout)
	defer cancel()
	return streamSQLToJSONWithConn(conn, dlCtx, ctx, sqlQuery, writer, DefaultDownloadMaxRows, DefaultDownloadMaxBytes)
}

func streamSQLToJSONWithConn(
	conn *sqlx.Conn,
	queryCtx context.Context,
	parentCtx context.Context,
	sqlQuery string,
	writer io.Writer,
	maxRows int,
	maxBytes int64,
) error {
	rows, err := conn.QueryContext(queryCtx, sqlQuery)
	if err != nil {
		return fmt.Errorf("error executing query: %w", wrapQueryTimeoutErr(queryCtx, parentCtx, err))
	}
	defer rows.Close()

	// Get column names (stripping any Shaper #tag...: prefixes and deduplicating keys)
	columns, err := rows.Columns()
	if err != nil {
		return fmt.Errorf("error getting columns: %w", err)
	}
	for i, col := range columns {
		columns[i] = stripColumnTagDisplayName(col)
	}
	columns = deduplicateColumnNames(columns)

	lw := &limitedWriter{w: writer, max: maxBytes}

	// Prepare containers for row data
	values := make([]any, len(columns))
	valuePtrs := make([]any, len(columns))
	for i := range values {
		valuePtrs[i] = &values[i]
	}

	first := true
	rowCount := 0
	// Stream rows
	for rows.Next() {
		if maxRows > 0 && rowCount >= maxRows {
			return fmt.Errorf("%w (%d rows)", ErrDownloadTooManyRows, maxRows)
		}
		rowCount++

		// Scan the row into our value containers
		if err := rows.Scan(valuePtrs...); err != nil {
			return fmt.Errorf("error scanning row: %w", wrapQueryTimeoutErr(queryCtx, parentCtx, err))
		}

		// Convert values to map
		rowMap := make(map[string]any, len(columns))
		for i, colName := range columns {
			rowMap[colName] = jsonValue(values[i])
		}

		encoded, err := json.Marshal(rowMap)
		if err != nil {
			return fmt.Errorf("error encoding JSON record: %w", err)
		}
		encoded = append(encoded, '\n')

		if first {
			// Check combined size including opening '[' and closing ']' before committing first byte
			if maxBytes > 0 && int64(len(encoded))+2 > maxBytes {
				return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxBytes)
			}
			if _, err := lw.Write([]byte("[")); err != nil {
				return fmt.Errorf("error writing JSON start: %w", err)
			}
			first = false
		} else {
			if maxBytes > 0 && int64(len(encoded))+2 > maxBytes-lw.written {
				return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxBytes)
			}
			if _, err := lw.Write([]byte(",")); err != nil {
				return fmt.Errorf("error writing JSON separator: %w", err)
			}
		}

		if _, err := lw.Write(encoded); err != nil {
			return fmt.Errorf("error writing JSON record: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		return wrapQueryTimeoutErr(queryCtx, parentCtx, err)
	}

	if first {
		if _, err := lw.Write([]byte("[]")); err != nil {
			return fmt.Errorf("error writing empty JSON array: %w", err)
		}
		return nil
	}

	if _, err := lw.Write([]byte("]")); err != nil {
		return fmt.Errorf("error writing JSON end: %w", err)
	}

	return nil
}

func jsonValue(value any) any {
	if value == nil {
		return nil
	}

	switch v := value.(type) {
	case []byte:
		if isUUID(v) {
			return formatUUID(v)
		}
		return string(v)
	case duckdb.Interval:
		return intervalToString(v)
	case duckdb.Decimal:
		return v.Float64()
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		return normalizeUnionFloat64(f)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		return v
	case duckdb.Union:
		return jsonValue(v.Value)
	case []any:
		res := make([]any, len(v))
		for i, item := range v {
			res[i] = jsonValue(item)
		}
		return res
	case map[string]any:
		res := make(map[string]any, len(v))
		for k, item := range v {
			res[k] = jsonValue(item)
		}
		return res
	case duckdb.Map:
		res := make(map[string]any, len(v))
		for k, item := range v {
			res[fmt.Sprint(k)] = jsonValue(item)
		}
		return res
	case duckdb.OrderedMap:
		keys := v.Keys()
		vals := v.Values()
		res := make(map[string]any, len(keys))
		for i := range keys {
			res[fmt.Sprint(keys[i])] = jsonValue(vals[i])
		}
		return res
	case *duckdb.OrderedMap:
		if v == nil {
			return nil
		}
		keys := v.Keys()
		vals := v.Values()
		res := make(map[string]any, len(keys))
		for i := range keys {
			res[fmt.Sprint(keys[i])] = jsonValue(vals[i])
		}
		return res
	default:
		return v
	}
}

type csvStreamLimitsKeyType struct{}

type csvStreamLimits struct {
	parentCtx context.Context
	maxRows   int
	maxBytes  int64
}

func withCSVStreamLimits(queryCtx, parentCtx context.Context, maxRows int, maxBytes int64) context.Context {
	return context.WithValue(queryCtx, csvStreamLimitsKeyType{}, csvStreamLimits{
		parentCtx: parentCtx,
		maxRows:   maxRows,
		maxBytes:  maxBytes,
	})
}

// StreamSQLToCSVWithConn executes a single SQL query using an existing connection and streams the result as CSV.
func StreamSQLToCSVWithConn(
	conn *sqlx.Conn,
	ctx context.Context,
	sqlQuery string,
	writer io.Writer,
) error {
	queryCtx := ctx
	parentCtx := ctx
	maxRows := DefaultDownloadMaxRows
	maxBytes := int64(DefaultDownloadMaxBytes)
	if cfg, ok := ctx.Value(csvStreamLimitsKeyType{}).(csvStreamLimits); ok {
		parentCtx = cfg.parentCtx
		maxRows = cfg.maxRows
		maxBytes = cfg.maxBytes
	} else {
		var cancel context.CancelFunc
		queryCtx, cancel = withQueryTimeout(ctx, DefaultDownloadTimeout)
		defer cancel()
	}

	rows, err := conn.QueryContext(queryCtx, sqlQuery)
	if err != nil {
		return fmt.Errorf("error executing query: %w", wrapQueryTimeoutErr(queryCtx, parentCtx, err))
	}
	defer rows.Close()

	// Get column names (stripping any Shaper #tag...: prefixes and deduplicating keys)
	columns, err := rows.Columns()
	if err != nil {
		return fmt.Errorf("error getting columns: %w", err)
	}
	for i, col := range columns {
		columns[i] = stripColumnTagDisplayName(col)
	}
	columns = deduplicateColumnNames(columns)

	lw := &limitedWriter{w: writer, max: maxBytes}
	csvWriter := csv.NewWriter(lw)

	// Write header into buffer (flushed once the first row passes limits or when empty)
	if err := csvWriter.Write(columns); err != nil {
		return fmt.Errorf("error writing headers: %w", err)
	}

	// Prepare containers for row data
	values := make([]any, len(columns))
	valuePtrs := make([]any, len(columns))
	for i := range values {
		valuePtrs[i] = &values[i]
	}

	// Stream rows
	rowCount := 0
	for rows.Next() {
		if maxRows > 0 && rowCount >= maxRows {
			return fmt.Errorf("%w (%d rows)", ErrDownloadTooManyRows, maxRows)
		}
		rowCount++

		// Scan the row into our value containers
		if err := rows.Scan(valuePtrs...); err != nil {
			return fmt.Errorf("error scanning row: %w", wrapQueryTimeoutErr(queryCtx, parentCtx, err))
		}

		// Convert values to strings
		record := make([]string, len(columns))
		for i, value := range values {
			record[i] = formatValue(value)
		}

		// Write the record
		if err := csvWriter.Write(record); err != nil {
			return fmt.Errorf("error writing record: %w", err)
		}

		// Flush periodically to ensure streaming and enforce byte limits eagerly
		csvWriter.Flush()
		if err := csvWriter.Error(); err != nil {
			return fmt.Errorf("error flushing CSV writer: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		return wrapQueryTimeoutErr(queryCtx, parentCtx, err)
	}

	csvWriter.Flush()
	if err := csvWriter.Error(); err != nil {
		return fmt.Errorf("error flushing CSV writer: %w", err)
	}

	return nil
}

// Stream the result of a dashboard query as XLSX file to client.
// Same as dashboard, it handles variables from JWT and from URL params.
// We format headers and different values in a way that is suitable for Excel.
// Note that while the interface is streaming, the whole file is rendered in memory.
// This is a restriction of the excelize library and maybe of the XLSX format itself.
func StreamQueryXLSX(
	app *App,
	ctx context.Context,
	dashboardId string,
	params url.Values,
	queryID int,
	variables map[string]any,
	writer io.Writer,
) error {
	// Get dashboard content
	dashboard, err := GetDashboardInfo(app, ctx, dashboardId)
	if err != nil {
		return fmt.Errorf("error getting dashboard: %w", err)
	}
	ctx = context.WithValue(ctx, dashboardPathKey, dashboard.Path)
	cleanContent := util.StripSQLComments(dashboard.Content)
	sqls, err := util.SplitSQLQueries(cleanContent)
	if err != nil {
		return fmt.Errorf("failed to split SQL queries: %w", err)
	}

	dlCtx, cancel := withQueryTimeout(ctx, app.downloadTimeout())
	defer cancel()

	conn, cleanup, varPrefix, varCleanup, query, err := prepareDownloadQuery(app, dlCtx, dashboardId, sqls, queryID, "xlsx", params, variables)
	if err != nil {
		return wrapQueryTimeoutErr(dlCtx, ctx, err)
	}
	defer cleanup()

	// Create a new XLSX file
	xlsx := excelize.NewFile()
	defer func() { _ = xlsx.Close() }()
	// TODO: Support specifying sheet name
	sheetName := "Sheet1"

	// Create header style with bold font
	headerStyle, err := xlsx.NewStyle(&excelize.Style{
		Font: &excelize.Font{
			Bold: true,
		},
		Alignment: &excelize.Alignment{
			Horizontal: "center",
			Vertical:   "center",
		},
	})
	if err != nil {
		return fmt.Errorf("error creating header style: %w", err)
	}

	styles := map[string]int{
		"datetime": createStyle(xlsx, &excelize.Style{
			NumFmt: 22, // "m/d/yy h:mm"
			Alignment: &excelize.Alignment{
				Horizontal: "center",
			},
		}),
		"number": createStyle(xlsx, &excelize.Style{
			Alignment: &excelize.Alignment{
				Horizontal: "right",
			},
		}),
		"text": createStyle(xlsx, &excelize.Style{
			Alignment: &excelize.Alignment{
				Horizontal: "left",
				WrapText:   true,
			},
		}),
		"interval": createStyle(xlsx, &excelize.Style{
			NumFmt: 46, // "[h]:mm:ss"
			Alignment: &excelize.Alignment{
				Horizontal: "center",
			},
		}),
	}

	rows, err := conn.QueryContext(dlCtx, varPrefix+query+";")
	if err != nil {
		err = wrapQueryTimeoutErr(dlCtx, ctx, err)
	}
	if varCleanup != "" {
		cCtx, cCancel := cleanupContext(ctx)
		_, cleanupErr := conn.ExecContext(cCtx, varCleanup)
		cCancel()
		if cleanupErr != nil {
			if rows != nil {
				_ = rows.Close()
			}
			if err != nil {
				return fmt.Errorf("error executing query: %w", err)
			}
			return fmt.Errorf("Error cleaning up vars in query %d: %w", queryID, cleanupErr)
		}
	}
	if err != nil {
		return fmt.Errorf("error executing query: %w", err)
	}
	defer rows.Close()

	// Get column names (stripping any Shaper #tag...: prefixes and deduplicating keys)
	columns, err := rows.Columns()
	if err != nil {
		return fmt.Errorf("error getting columns: %w", err)
	}
	for i, col := range columns {
		columns[i] = stripColumnTagDisplayName(col)
	}
	columns = deduplicateColumnNames(columns)

	// Initialize maxWidths slice to track maximum width for each column
	maxWidths := make([]float64, len(columns))

	maxRows := app.xlsxMaxRows()
	maxCellBytes := app.xlsxMaxBytes()
	var totalBytes int64

	// Write headers
	for colIdx, column := range columns {
		totalBytes += int64(len(column)) + 16
		if maxCellBytes > 0 && totalBytes > maxCellBytes {
			return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxCellBytes)
		}
		cell, err := excelize.CoordinatesToCellName(colIdx+1, 1)
		if err != nil {
			return fmt.Errorf("error converting coordinates: %w", err)
		}
		_ = xlsx.SetCellValue(sheetName, cell, column)
		_ = xlsx.SetCellStyle(sheetName, cell, cell, headerStyle)
		maxWidths[colIdx] = float64(len(column)) + 2 // Start with header width + padding
	}

	// Prepare containers for row data
	values := make([]any, len(columns))
	valuePtrs := make([]any, len(columns))
	for i := range values {
		valuePtrs[i] = &values[i]
	}

	// Stream rows
	rowCount := 0
	rowIdx := 2 // Start from row 2 (after headers)
	for rows.Next() {
		if maxRows > 0 && rowCount >= maxRows {
			return fmt.Errorf("%w (%d rows)", ErrDownloadTooManyRows, maxRows)
		}
		rowCount++

		// Scan the row into our value containers
		if err := rows.Scan(valuePtrs...); err != nil {
			scanErr := wrapQueryTimeoutErr(dlCtx, ctx, err)
			if closeErr := rows.Close(); closeErr != nil {
				return fmt.Errorf("Error closing rows after scan error. Scan Err: %w. Close Err: %v", scanErr, closeErr)
			}
			return fmt.Errorf("error scanning row: %w", scanErr)
		}

		var rowBudget int64
		if maxCellBytes > 0 {
			rowBudget = maxCellBytes - totalBytes
			if rowBudget < 0 {
				rowBudget = 0
			}
		}
		rowBytes, exceeded := estimateRowBytesBounded(values, rowBudget)
		totalBytes += rowBytes
		if exceeded || (maxCellBytes > 0 && totalBytes > maxCellBytes) {
			return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxCellBytes)
		}

		// Write values to cells
		for colIdx, value := range values {
			cell, err := excelize.CoordinatesToCellName(colIdx+1, rowIdx)
			if err != nil {
				if closeErr := rows.Close(); closeErr != nil {
					return fmt.Errorf("Error closing rows after excel error. Excel Err: %w. Close Err: %v", err, closeErr)
				}
				return fmt.Errorf("error converting coordinates: %w", err)
			}
			// Apply appropriate formatting based on data type
			handleCellValue(value, xlsx, sheetName, cell, styles)

			// Update maximum width for this column
			width := getDisplayWidth(value) + 2 // +2 for padding
			maxWidths[colIdx] = math.Max(maxWidths[colIdx], width)
		}

		rowIdx++
	}

	if err := rows.Err(); err != nil {
		return wrapQueryTimeoutErr(dlCtx, ctx, err)
	}

	// Set column widths based on content
	for colIdx := range columns {
		colName, err := excelize.ColumnNumberToName(colIdx + 1)
		if err != nil {
			return fmt.Errorf("error converting column number: %w", err)
		}
		// Clamp width between minimum of 6 and maximum of 100
		width := math.Max(6, math.Min(100, maxWidths[colIdx]))
		_ = xlsx.SetColWidth(sheetName, colName, colName, width)
	}

	// Set up autofilter
	lastCol, _ := excelize.ColumnNumberToName(len(columns))
	filterRange := fmt.Sprintf("A1:%s%d", lastCol, rowIdx-1)
	_ = xlsx.AutoFilter(sheetName, filterRange, []excelize.AutoFilterOptions{})

	// Freeze the header row
	_ = xlsx.SetPanes(sheetName, &excelize.Panes{
		Freeze:      true,
		Split:       false,
		XSplit:      0,
		YSplit:      1,
		TopLeftCell: "A2",
		ActivePane:  "bottomLeft",
	})

	// Write the XLSX file to the writer under the download byte cap
	lw := &limitedWriter{w: writer, max: app.downloadMaxBytes()}
	return xlsx.Write(lw)
}

// getDisplayWidth returns the approximate display width of a value.
// This is a simple implementation that could be enhanced for better accuracy.
func getDisplayWidth(value any) float64 {
	if value == nil {
		return 4 // Width of "null"
	}

	switch v := value.(type) {
	case time.Time:
		return 20 // Approximate width for RFC3339 format
	case duckdb.Interval:
		return float64(len(intervalToString(v)))
	case duckdb.Union:
		return getDisplayWidth(v.Value)
	default:
		str := fmt.Sprintf("%v", value)
		return float64(len(str))
	}
}

func handleCellValue(value any, xlsx *excelize.File, sheetName string, cell string, styles map[string]int) {
	if value == nil {
		_ = xlsx.SetCellValue(sheetName, cell, "")
		_ = xlsx.SetCellStyle(sheetName, cell, cell, styles["text"])
		return
	}
	switch v := value.(type) {
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		_ = xlsx.SetCellValue(sheetName, cell, v)
		_ = xlsx.SetCellStyle(sheetName, cell, cell, styles["number"])
	case *big.Int:
		if v == nil {
			_ = xlsx.SetCellValue(sheetName, cell, "")
			_ = xlsx.SetCellStyle(sheetName, cell, cell, styles["text"])
			return
		}
		if v.IsInt64() {
			_ = xlsx.SetCellValue(sheetName, cell, v.Int64())
		} else if v.IsUint64() {
			_ = xlsx.SetCellValue(sheetName, cell, v.Uint64())
		} else {
			f, _ := v.Float64()
			_ = xlsx.SetCellValue(sheetName, cell, f)
		}
		_ = xlsx.SetCellStyle(sheetName, cell, cell, styles["number"])
	case duckdb.Decimal:
		_ = xlsx.SetCellValue(sheetName, cell, v.Float64())
		_ = xlsx.SetCellStyle(sheetName, cell, cell, styles["number"])
	case time.Time:
		_ = xlsx.SetCellValue(sheetName, cell, v)
		_ = xlsx.SetCellStyle(sheetName, cell, cell, styles["datetime"])
	case duckdb.Interval:
		_ = xlsx.SetCellFloat(sheetName, cell, intervalToDays(v), 6, 64) // 6 decimal places precision
		_ = xlsx.SetCellStyle(sheetName, cell, cell, styles["interval"])
	default:
		_ = xlsx.SetCellValue(sheetName, cell, formatValue(v))
		_ = xlsx.SetCellStyle(sheetName, cell, cell, styles["text"])
	}
}

func isUUID(s []byte) bool {
	return len(s) == 16
}

// formatValue converts various types to their string representation
// TODO: We are not handling TIME values. Currently they are treated as timestamps with epoc date.
func formatValue(value any) string {
	if value == nil {
		return ""
	}

	switch v := value.(type) {
	case []byte:
		if isUUID(v) {
			return formatUUID(v)
		}
		return string(v)
	case duckdb.Interval:
		return intervalToString(v)
	case time.Time:
		return v.Format(time.RFC3339)
	// handle list and array types
	case []any:
		var strValues []string
		for _, item := range v {
			strValues = append(strValues, formatValue(item))
		}
		return strings.Join(strValues, ", ")
	case duckdb.Union:
		return formatValue(v.Value)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// Express an interval as a number of days with fractions
func intervalToDays(interval duckdb.Interval) float64 {
	// Handle months (approximate months to days)
	days := float64(interval.Days + (interval.Months * 30))
	// Convert micros to days
	daysFromMicros := float64(interval.Micros) / MICROSECONDS_PER_DAY
	return days + daysFromMicros
}

// string looks like "10d 5h 30m 15.068s"
func intervalToString(interval duckdb.Interval) string {
	var parts []string

	// Handle months (convert to days for simplicity)
	totalDays := interval.Days + (interval.Months * 30) // approximate months to days
	if totalDays != 0 {
		parts = append(parts, fmt.Sprintf("%dd", totalDays))
	}

	// Handle time components from micros
	remainingMicros := interval.Micros

	// Calculate hours
	hours := remainingMicros / (3600 * 1000000)
	if hours != 0 {
		parts = append(parts, fmt.Sprintf("%dh", hours))
		remainingMicros -= hours * 3600 * 1000000
	}

	// Calculate minutes
	minutes := remainingMicros / (60 * 1000000)
	if minutes != 0 {
		parts = append(parts, fmt.Sprintf("%dm", minutes))
		remainingMicros -= minutes * 60 * 1000000
	}

	// Calculate seconds (including fractional part)
	seconds := float64(remainingMicros) / 1000000.0
	if seconds != 0 || len(parts) == 0 { // include 0s if no other parts
		parts = append(parts, fmt.Sprintf("%.3fs", seconds))
	}
	return strings.Join(parts, " ")
}

func createStyle(xlsx *excelize.File, style *excelize.Style) int {
	styleID, _ := xlsx.NewStyle(style)
	return styleID
}

func getVarPrefix(app *App, conn *sqlx.Conn, ctx context.Context, sqlQueries []string, queryParams url.Values, variables map[string]any) (string, string, error) {
	if dbName := app.internalDBName(); dbName != "" {
		searchPath := fmt.Sprintf("SET search_path = 'main,\"%s\".main,system';", util.EscapeSQLIdentifier(dbName))
		if _, err := conn.ExecContext(ctx, searchPath); err != nil {
			return "", "", fmt.Errorf("Error setting search path: %v", err)
		}
	}

	var exec *sqlExecRunner
	hooks := sqlExecHooks{
		onRenderQuery: func(_ int, _ string, cols []parsedColumn, queryRows Rows, rInfo renderInfo) (bool, error) {
			_, err := exec.collectVarsForQuery(cols, queryRows, rInfo)
			return false, err
		},
	}

	var err error
	exec, err = newSQLExecRunner(app, ctx, conn, "", sqlQueries, queryParams, variables, hooks, false)
	if err != nil {
		return "", "", err
	}

	if err := exec.runRange(0, len(sqlQueries), 0); err != nil {
		return "", "", err
	}

	varPrefix, varCleanup := buildVarPrefix(app, exec.singleVars, exec.multiVars)
	return varPrefix, varCleanup, nil
}
