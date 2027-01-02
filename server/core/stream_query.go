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
	"unicode/utf8"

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

const controlUnionTagSQLRegex = `(dropdown_varchar|dropdown_multi_varchar|datepicker_(?:from_|to_)?(?:date|timestamp|timestamptz)|input_varchar|tab_varchar|tab_end_varchar|section_varchar|download_(?:csv|xlsx|json|pdf)_varchar)`
const controlColumnTagSQLRegex = `^#(dropdown|datepicker|input|tab|section|download)([.:]|$)`
const controlStructFieldTagSQLRegex = `(?:"|')#(dropdown|datepicker|input|tab|section|download)([.:=()]|"|'|$)`

var shaperBuiltinTypeNames = func() map[string]bool {
	m := make(map[string]bool, len(dbTypes))
	for _, t := range dbTypes {
		m[strings.ToUpper(t.Name)] = true
	}
	return m
}()

// isEffectiveSideEffect reports whether sqlString is a side-effect statement,
// including EXPLAIN [ANALYZE] / EXPLAIN (...) wrappers around side-effect
// DDL/session statements (DuckDB executes the wrapped statement under
// EXPLAIN ANALYZE / EXPLAIN (ANALYZE)).
func isEffectiveSideEffect(app *App, sqlString string) bool {
	s := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sqlString))
	if s == "" {
		return false
	}
	if isSideEffect(app, s) {
		return true
	}
	upper := strings.ToUpper(s)
	if matchesPrefix(upper, []string{"EXPLAIN"}) {
		rest := strings.TrimSpace(s[len("EXPLAIN"):])
		if strings.HasPrefix(rest, "(") {
			if _, afterParens, err := splitParenthesized(rest); err == nil {
				rest = strings.TrimSpace(afterParens)
			}
		} else if matchesPrefix(strings.ToUpper(rest), []string{"ANALYZE"}) {
			rest = strings.TrimSpace(rest[len("ANALYZE"):])
		}
		return isEffectiveSideEffect(app, rest)
	}
	return false
}

// hasCatalogControlObjects inspects the connection's DuckDB catalog for any
// persistent or temporary table/view column (either legacy UNION type, `#tag`
// column name, or STRUCT containing a `#tag` field), session variable,
// user-defined compound/UNION type alias, or user macro that could produce or
// reference a Shaper variable/control/download tag. It also reports whether any
// external SQL database (postgres/mysql/sqlite) is attached so callers can fail
// closed on wildcard (`SELECT *`) queries without issuing remote catalog scans.
// Fails closed (returns true, true) on any error.
func hasCatalogControlObjects(app *App, ctx context.Context, conn *sqlx.Conn) (hasControl bool, hasExternalSQLDB bool) {
	primaryDB := app.internalDBName()
	if primaryDB == "" {
		var dbs []string
		if err := conn.SelectContext(ctx, &dbs, `SELECT database_name FROM duckdb_databases() WHERE NOT internal`); err == nil && len(dbs) == 1 {
			primaryDB = dbs[0]
		}
	}

	if err := conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM duckdb_databases()
			WHERE NOT internal AND type IN ('postgres', 'mysql', 'sqlite')
		)
	`).Scan(&hasExternalSQLDB); err != nil {
		return true, true
	}

	var hasColOrVar bool
	err := conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM duckdb_columns()
			WHERE NOT internal
			  AND database_name IN (SELECT database_name FROM duckdb_databases() WHERE type IS NULL OR type NOT IN ('postgres', 'mysql', 'sqlite'))
			  AND (
				data_type IS NULL
				OR regexp_matches(lower(data_type), $1)
				OR (column_name IS NOT NULL AND regexp_matches(column_name, $2))
				OR regexp_matches(data_type, $3)
			  )
		) OR EXISTS (
			SELECT 1 FROM duckdb_variables()
			WHERE type IS NULL
			   OR regexp_matches(lower(type), $1)
			   OR regexp_matches(type, $3)
		)
	`, controlUnionTagSQLRegex, controlColumnTagSQLRegex, controlStructFieldTagSQLRegex).Scan(&hasColOrVar)
	if err != nil || hasColOrVar {
		return true, hasExternalSQLDB
	}

	typeRows, err := conn.QueryContext(ctx, `
		SELECT database_name, schema_name, upper(type_name), logical_type
		FROM duckdb_types()
		WHERE NOT internal
		  AND database_name IN (SELECT database_name FROM duckdb_databases() WHERE type IS NULL OR type NOT IN ('postgres', 'mysql', 'sqlite'))
		  AND logical_type IN ('UNION', 'STRUCT', 'LIST', 'ARRAY', 'MAP')
	`)
	if err != nil {
		return true, hasExternalSQLDB
	}
	defer func() { _ = typeRows.Close() }()
	for typeRows.Next() {
		var dbName, schemaName, typeName, logicalType sql.NullString
		if err := typeRows.Scan(&dbName, &schemaName, &typeName, &logicalType); err != nil {
			return true, hasExternalSQLDB
		}
		isShaperBuiltin := primaryDB != "" &&
			dbName.Valid && dbName.String == primaryDB &&
			schemaName.Valid && schemaName.String == "main" &&
			logicalType.Valid && logicalType.String == "UNION" &&
			typeName.Valid && shaperBuiltinTypeNames[typeName.String]
		if !isShaperBuiltin {
			return true, hasExternalSQLDB
		}
	}
	if err := typeRows.Err(); err != nil {
		return true, hasExternalSQLDB
	}

	// Because duckdb_functions() does not expose macro default parameter
	// expressions, fail closed whenever any non-internal user macro exists
	// other than Shaper's own persistent BOXPLOT macro.
	var hasUserMacro bool
	err = conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM duckdb_functions()
			WHERE NOT internal
			  AND database_name IN (SELECT database_name FROM duckdb_databases() WHERE type IS NULL OR type NOT IN ('postgres', 'mysql', 'sqlite'))
			  AND function_type IN ('macro', 'table_macro')
			  AND NOT (
			      $1 <> ''
			      AND database_name = $1
			      AND schema_name = 'main'
			      AND upper(function_name) = 'BOXPLOT'
			  )
		)
	`, primaryDB).Scan(&hasUserMacro)
	if err != nil || hasUserMacro {
		return true, hasExternalSQLDB
	}

	return false, hasExternalSQLDB
}

func hasMatchingDownloadDef(app *App, sqls []string, downloadType string) bool {
	allowTypeTags := app.allowTypeTagSyntax()
	for _, s := range sqls {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		info := classifySQLCustomTypesWithOptions(trimmed, allowTypeTags)
		if info.parsedOK && info.hasDownloadType(downloadType) {
			return true
		}
	}
	return false
}

func nextNonEmptySQLIndex(sqls []string, start int) int {
	for i := start; i < len(sqls); i++ {
		if strings.TrimSpace(sqls[i]) != "" {
			return i
		}
	}
	return -1
}

// newDownloadSkipHook returns a sqlExecHooks.shouldSkipQuery predicate that
// restricts execution to statements that can affect session state (via
// isEffectiveSideEffect), define variables, or control active execution flow
// (tabs/hidden sections). Non-variable render queries (charts, tables, labels,
// CSS, etc.) and unnecessary DOWNLOAD_* / #download.* definitions are skipped.
// When includeDataDownloads is true (used by query_id=-1 discovery), active
// DOWNLOAD_CSV/XLSX/JSON (#download.csv/xlsx/json) definitions are executed so
// their following data queries are recorded as activeDownloadTargets.
func newDownloadSkipHook(
	app *App,
	ctx context.Context,
	conn *sqlx.Conn,
	sqls []string,
	targetQueryID int,
	includeDataDownloads bool,
) (func(int, string, bool) bool, func() bool) {
	allowTypeTags := app.allowTypeTagSyntax()
	catalogChecked := false
	disableSkipping := false
	hasExternalSQLDB := false
	skippedAny := false

	canSkipByCatalog := func(hasStar bool) bool {
		if !catalogChecked {
			disableSkipping, hasExternalSQLDB = hasCatalogControlObjects(app, ctx, conn)
			catalogChecked = true
		}
		if disableSkipping {
			return false
		}
		// Attached postgres/mysql/sqlite catalogs are excluded from duckdb_columns()
		// for latency, so fail closed on wildcard queries that could pull `#tag`
		// columns from remote tables or views.
		if hasStar && hasExternalSQLDB {
			return false
		}
		return true
	}

	hook := func(queryIndex int, sqlString string, hideNextContentSection bool) bool {
		if isEffectiveSideEffect(app, sqlString) {
			catalogChecked = false
			return false
		}
		info := classifySQLCustomTypesWithOptions(sqlString, allowTypeTags)
		if !info.parsedOK {
			// Fail closed for non-SELECT statements (e.g. PIVOT, EXPLAIN) and
			// invalidate catalog check in case the statement mutated session state.
			catalogChecked = false
			return false
		}
		if info.hasVarOrControl {
			return false
		}
		if info.hasDataDownload {
			if includeDataDownloads || hideNextContentSection {
				return false
			}
			nextIdx := nextNonEmptySQLIndex(sqls, queryIndex+1)
			if nextIdx >= 0 && (targetQueryID < 0 || nextIdx < targetQueryID) {
				nextSQL := strings.TrimSpace(sqls[nextIdx])
				if isEffectiveSideEffect(app, nextSQL) {
					return false
				}
				nextInfo := classifySQLCustomTypesWithOptions(nextSQL, allowTypeTags)
				if !nextInfo.parsedOK || nextInfo.hasVarOrControl || nextInfo.hasDataDownload || nextInfo.hasPDFDownload {
					return false
				}
			}
			if !canSkipByCatalog(info.hasStar) {
				return false
			}
			skippedAny = true
			return true
		}
		if info.hasPDFDownload {
			if hideNextContentSection {
				return false
			}
			if !canSkipByCatalog(info.hasStar) {
				return false
			}
			skippedAny = true
			return true
		}
		if !canSkipByCatalog(info.hasStar) {
			return false
		}
		skippedAny = true
		return true
	}

	return hook, func() bool { return skippedAny }
}

func discoverDownloadQueryID(
	app *App,
	ctx context.Context,
	dashboardID string,
	sqls []string,
	downloadType string,
	params url.Values,
	variables map[string]any,
	skipNonPrep bool,
) ([]int, []int, bool, error) {
	discConn, discInPgTx, discCleanup, err := app.getDashboardConn(ctx, variables)
	if err != nil {
		return nil, nil, false, err
	}
	defer discCleanup()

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
			boundedDiscSQL, isDiscBudgetExceeded, discBudgetCleanup := prepareBoundedSelectQuery(
				app.hasBudgetUDF(ctx),
				sqlString,
				app.downloadMaxRows(),
				inEngineDownloadBudget(app.downloadMaxBytes()),
			)
			defer discBudgetCleanup()
			rows, err := discConn.QueryxContext(ctx, boundedDiscSQL+";")
			if err != nil && (isDiscBudgetExceeded() || isBudgetExceededErr(err)) {
				err = fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, app.downloadMaxBytes())
			}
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
			defer func() { _ = rows.Close() }()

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
				scannedRows, scannedCols, scanErr := app.scanDashboardRows(ctx, rows, queryIndex, dashboardID)
				if scanErr != nil && (isDiscBudgetExceeded() || isBudgetExceededErr(scanErr)) {
					return nil, nil, fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, app.downloadMaxBytes())
				}
				return scannedRows, scannedCols, scanErr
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
				if isDiscBudgetExceeded() || isBudgetExceededErr(err) {
					return nil, nil, fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, app.downloadMaxBytes())
				}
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

	didSkip := func() bool { return false }
	if skipNonPrep {
		discHooks.shouldSkipQuery, didSkip = newDownloadSkipHook(app, ctx, discConn, sqls, -1, true)
	}

	discExec, err = newSQLExecRunner(app, ctx, discConn, dashboardID, sqls, params, variables, discHooks, discInPgTx)
	if err != nil {
		return nil, nil, false, err
	}
	if err := discExec.runRange(0, len(sqls), 0); err != nil {
		return nil, nil, false, err
	}
	return activeDownloadTargets, activeContentQueries, didSkip(), nil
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
		var activeDownloadTargets []int
		var activeContentQueries []int
		var skippedAny bool
		var err error
		if hasMatchingDownloadDef(app, sqls, downloadType) {
			activeDownloadTargets, activeContentQueries, skippedAny, err = discoverDownloadQueryID(app, ctx, dashboardID, sqls, downloadType, params, variables, true)
			if err != nil {
				return nil, nil, "", "", "", err
			}
		} else {
			skippedAny = true
		}
		if len(activeDownloadTargets) == 0 && skippedAny {
			activeDownloadTargets, activeContentQueries, _, err = discoverDownloadQueryID(app, ctx, dashboardID, sqls, downloadType, params, variables, false)
			if err != nil {
				return nil, nil, "", "", "", err
			}
		}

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
	skipHook, _ := newDownloadSkipHook(app, ctx, conn, sqls, queryID, false)
	var exec *sqlExecRunner
	hooks := sqlExecHooks{
		onBeforeQuery: func(queryIndex int, _ string) (bool, error) {
			if queryIndex == queryID {
				targetReached = true
				return true, nil
			}
			return false, nil
		},
		shouldSkipQuery: skipHook,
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

	boundedQuery, isBudgetExceeded, budgetCleanup := prepareBoundedSelectQuery(app.hasBudgetUDF(dlCtx), query, app.downloadMaxRows(), inEngineDownloadBudget(app.downloadMaxBytes()))
	defer budgetCleanup()
	return StreamSQLToCSVWithConn(conn, withCSVStreamLimits(dlCtx, ctx, app.downloadMaxRows(), app.downloadMaxBytes(), isBudgetExceeded), varPrefix+boundedQuery+";", writer)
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
	hasBudget := ensureBudgetUDFForDB(dlCtx, db)
	conn, err := db.Connx(dlCtx)
	if err != nil {
		return fmt.Errorf("Error getting conn: %w", wrapQueryTimeoutErr(dlCtx, ctx, err))
	}
	defer conn.Close()

	varPrefix, _ := buildVarPrefix(app, nil, nil)
	boundedQuery, isBudgetExceeded, budgetCleanup := prepareBoundedSelectQuery(hasBudget, sqlQuery, app.downloadMaxRows(), inEngineDownloadBudget(app.downloadMaxBytes()))
	defer budgetCleanup()
	return StreamSQLToCSVWithConn(conn, withCSVStreamLimits(dlCtx, ctx, app.downloadMaxRows(), app.downloadMaxBytes(), isBudgetExceeded), varPrefix+boundedQuery+";", writer)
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

	boundedQuery, isBudgetExceeded, budgetCleanup := prepareBoundedSelectQuery(app.hasBudgetUDF(dlCtx), query, app.downloadMaxRows(), inEngineDownloadBudget(app.downloadMaxBytes()))
	defer budgetCleanup()
	return streamSQLToJSONWithConn(conn, dlCtx, ctx, varPrefix+boundedQuery+";", writer, app.downloadMaxRows(), app.downloadMaxBytes(), isBudgetExceeded)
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
	hasBudget := ensureBudgetUDFForDB(dlCtx, db)
	conn, err := db.Connx(dlCtx)
	if err != nil {
		return fmt.Errorf("Error getting conn: %w", wrapQueryTimeoutErr(dlCtx, ctx, err))
	}
	defer conn.Close()

	varPrefix, _ := buildVarPrefix(app, nil, nil)
	boundedQuery, isBudgetExceeded, budgetCleanup := prepareBoundedSelectQuery(hasBudget, sqlQuery, app.downloadMaxRows(), inEngineDownloadBudget(app.downloadMaxBytes()))
	defer budgetCleanup()
	return streamSQLToJSONWithConn(conn, dlCtx, ctx, varPrefix+boundedQuery+";", writer, app.downloadMaxRows(), app.downloadMaxBytes(), isBudgetExceeded)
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
	return streamSQLToJSONWithConn(conn, dlCtx, ctx, sqlQuery, writer, DefaultDownloadMaxRows, DefaultDownloadMaxBytes, nil)
}

func streamSQLToJSONWithConn(
	conn *sqlx.Conn,
	queryCtx context.Context,
	parentCtx context.Context,
	sqlQuery string,
	writer io.Writer,
	maxRows int,
	maxBytes int64,
	isBudgetExceeded func() bool,
) error {
	rows, err := conn.QueryContext(queryCtx, sqlQuery)
	if err != nil {
		if (isBudgetExceeded != nil && isBudgetExceeded()) || isBudgetExceededErr(err) {
			return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxBytes)
		}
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
		if (isBudgetExceeded != nil && isBudgetExceeded()) || isBudgetExceededErr(err) {
			return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxBytes)
		}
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
	parentCtx        context.Context
	maxRows          int
	maxBytes         int64
	isBudgetExceeded func() bool
}

func withCSVStreamLimits(queryCtx, parentCtx context.Context, maxRows int, maxBytes int64, isBudgetExceeded func() bool) context.Context {
	return context.WithValue(queryCtx, csvStreamLimitsKeyType{}, csvStreamLimits{
		parentCtx:        parentCtx,
		maxRows:          maxRows,
		maxBytes:         maxBytes,
		isBudgetExceeded: isBudgetExceeded,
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
	var isBudgetExceeded func() bool
	if cfg, ok := ctx.Value(csvStreamLimitsKeyType{}).(csvStreamLimits); ok {
		parentCtx = cfg.parentCtx
		maxRows = cfg.maxRows
		maxBytes = cfg.maxBytes
		isBudgetExceeded = cfg.isBudgetExceeded
	} else {
		var cancel context.CancelFunc
		queryCtx, cancel = withQueryTimeout(ctx, DefaultDownloadTimeout)
		defer cancel()
	}

	rows, err := conn.QueryContext(queryCtx, sqlQuery)
	if err != nil {
		if (isBudgetExceeded != nil && isBudgetExceeded()) || isBudgetExceededErr(err) {
			return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxBytes)
		}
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
		if (isBudgetExceeded != nil && isBudgetExceeded()) || isBudgetExceededErr(err) {
			return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxBytes)
		}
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

	maxRows := app.xlsxMaxRows()
	maxCellBytes := app.xlsxMaxBytes()

	boundedQuery, isBudgetExceeded, budgetCleanup := prepareBoundedSelectQuery(app.hasBudgetUDF(dlCtx), query, maxRows, inEngineRenderBudget(maxCellBytes))
	defer budgetCleanup()

	rows, err := conn.QueryContext(dlCtx, varPrefix+boundedQuery+";")
	if err != nil {
		if isBudgetExceeded() || isBudgetExceededErr(err) {
			err = fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxCellBytes)
		} else {
			err = wrapQueryTimeoutErr(dlCtx, ctx, err)
		}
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

	sw, err := xlsx.NewStreamWriter(sheetName)
	if err != nil {
		return fmt.Errorf("error creating XLSX stream writer: %w", err)
	}

	var totalBytes int64

	// Configure column widths and frozen header pane before writing rows
	headerCells := make([]any, len(columns))
	for colIdx, column := range columns {
		totalBytes += int64(len(column)) + xlsxCellOverheadBytes
		if maxCellBytes > 0 && totalBytes > maxCellBytes {
			return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxCellBytes)
		}
		width := math.Max(12, math.Min(50, float64(utf8.RuneCountInString(column))+4))
		_ = sw.SetColWidth(colIdx+1, colIdx+1, width)
		headerCells[colIdx] = excelize.Cell{StyleID: headerStyle, Value: column}
	}
	_ = sw.SetPanes(&excelize.Panes{
		Freeze:      true,
		Split:       false,
		XSplit:      0,
		YSplit:      1,
		TopLeftCell: "A2",
		ActivePane:  "bottomLeft",
	})
	if len(headerCells) > 0 {
		if err := sw.SetRow("A1", headerCells); err != nil {
			return fmt.Errorf("error writing XLSX headers: %w", err)
		}
	}

	// Prepare containers for row data
	values := make([]any, len(columns))
	valuePtrs := make([]any, len(columns))
	for i := range values {
		valuePtrs[i] = &values[i]
	}
	rowCells := make([]any, len(columns))

	// Stream rows directly through excelize's StreamWriter (which spills chunks
	// to temporary files past 16 MiB instead of holding all cells in Go heap).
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
		rowBytes, exceeded := estimateXLSXRowBytesBounded(values, rowBudget)
		totalBytes += rowBytes
		if exceeded || (maxCellBytes > 0 && totalBytes > maxCellBytes) {
			return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxCellBytes)
		}

		for colIdx, value := range values {
			rowCells[colIdx] = buildStreamCell(value, styles)
		}

		cell, err := excelize.CoordinatesToCellName(1, rowIdx)
		if err != nil {
			return fmt.Errorf("error converting coordinates: %w", err)
		}
		if err := sw.SetRow(cell, rowCells); err != nil {
			return fmt.Errorf("error writing XLSX row: %w", err)
		}

		rowIdx++
	}

	if err := rows.Err(); err != nil {
		if isBudgetExceeded() || isBudgetExceededErr(err) {
			return fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, maxCellBytes)
		}
		return wrapQueryTimeoutErr(dlCtx, ctx, err)
	}

	// Configure autofilter before flushing StreamWriter so it is serialized into the worksheet XML.
	if len(columns) > 0 {
		lastCol, _ := excelize.ColumnNumberToName(len(columns))
		filterRange := fmt.Sprintf("A1:%s%d", lastCol, rowIdx-1)
		_ = xlsx.AutoFilter(sheetName, filterRange, []excelize.AutoFilterOptions{})
	}

	if err := sw.Flush(); err != nil {
		return fmt.Errorf("error flushing XLSX stream writer: %w", err)
	}

	// Write the XLSX file to the writer under the download byte cap
	lw := &limitedWriter{w: writer, max: app.downloadMaxBytes()}
	return xlsx.Write(lw)
}

func buildStreamCell(value any, styles map[string]int) excelize.Cell {
	if value == nil {
		return excelize.Cell{StyleID: styles["text"], Value: ""}
	}
	switch v := value.(type) {
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		return excelize.Cell{StyleID: styles["number"], Value: v}
	case *big.Int:
		if v == nil {
			return excelize.Cell{StyleID: styles["text"], Value: ""}
		}
		if v.IsInt64() {
			return excelize.Cell{StyleID: styles["number"], Value: v.Int64()}
		}
		if v.IsUint64() {
			return excelize.Cell{StyleID: styles["number"], Value: v.Uint64()}
		}
		f, _ := v.Float64()
		return excelize.Cell{StyleID: styles["number"], Value: f}
	case duckdb.Decimal:
		return excelize.Cell{StyleID: styles["number"], Value: v.Float64()}
	case time.Time:
		return excelize.Cell{StyleID: styles["datetime"], Value: v}
	case duckdb.Interval:
		return excelize.Cell{StyleID: styles["interval"], Value: intervalToDays(v)}
	default:
		return excelize.Cell{StyleID: styles["text"], Value: formatValue(v)}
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

	skipHook, _ := newDownloadSkipHook(app, ctx, conn, sqlQueries, len(sqlQueries), false)
	var exec *sqlExecRunner
	hooks := sqlExecHooks{
		shouldSkipQuery: skipHook,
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
