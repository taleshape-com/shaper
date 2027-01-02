// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"shaper/server/util"
	"strings"
)

// These SQL statements are used only for their side effects and not to display anything.
// They are not visible in the dashboard output.
var sideEffectSQLStatements = [][]string{
	{"USE"},
	{"SET", "VARIABLE"},
	{"BEGIN"},
	{"COMMIT"},
	{"ROLLBACK"},
	{"ABORT"},
	{"CALL"},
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
	{"CREATE", "TEMP", "MACRO", "IF", "NOT", "EXISTS"},
	{"CREATE", "TEMP", "FUNCTION", "IF", "NOT", "EXISTS"},
	{"CREATE", "TEMPORARY", "MACRO", "IF", "NOT", "EXISTS"},
	{"CREATE", "TEMPORARY", "FUNCTION", "IF", "NOT", "EXISTS"},
	{"CREATE", "OR", "REPLACE", "TEMP", "MACRO"},
	{"CREATE", "OR", "REPLACE", "TEMP", "FUNCTION"},
	{"CREATE", "OR", "REPLACE", "TEMPORARY", "MACRO"},
	{"CREATE", "OR", "REPLACE", "TEMPORARY", "FUNCTION"},
}

// These SQL statements are allowed to read data.
var allowedDataReadingStatements = [][]string{
	{"SELECT"},
	{"FROM"},
	{"VALUES"},
	{"SUMMARIZE"},
	{"DESC"},
	{"DESCRIBE"},
	{"SHOW", "TABLES"},
	{"SHOW", "ALL", "TABLES"},
	{"PIVOT"},
	{"UNPIVOT"},
	{"EXPLAIN"},
}

var disallowedTaskStatements = [][]string{
	{"PRAGMA"},
}

var transactionControlStatements = [][]string{
	{"BEGIN"},
	{"COMMIT"},
	{"ROLLBACK"},
	{"ABORT"},
}

var (
	pgAttachTypeRegex   = regexp.MustCompile(`(?i)\bTYPE(?:\s*=\s*|\s+)['"]?postgres(?:ql|_scanner)?['"]?\b`)
	pgAttachSchemeRegex = regexp.MustCompile(`(?i)postgres(?:ql)?://`)
)

// isTransactionControlStatement returns true for SQL statements that start or
// end a transaction, including wrapped forms such as EXPLAIN [ANALYZE] COMMIT,
// parenthesized statements, or WITH-prefixed statements. These must be rejected
// when Shaper manages an active transaction (e.g. for PostgreSQL SET LOCAL
// session variable isolation).
func isTransactionControlStatement(sqlString string) bool {
	trimmed := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sqlString))
	if trimmed == "" {
		return false
	}
	upper := strings.ToUpper(trimmed)

	// Unwrap EXPLAIN [ANALYZE] <stmt>: DuckDB actually executes COMMIT/ROLLBACK
	// inside EXPLAIN ANALYZE.
	if matchesPrefix(upper, []string{"EXPLAIN"}) {
		rest := strings.TrimSpace(trimmed[len("EXPLAIN"):])
		if matchesPrefix(strings.ToUpper(rest), []string{"ANALYZE"}) {
			rest = strings.TrimSpace(rest[len("ANALYZE"):])
		}
		return isTransactionControlStatement(rest)
	}

	// Unwrap parenthesized statements like (COMMIT) or (SELECT 1) UNION (COMMIT)
	if strings.HasPrefix(trimmed, "(") {
		inner, remaining, err := splitParenthesized(trimmed)
		if err != nil {
			return false
		}
		if isTransactionControlStatement(inner) {
			return true
		}
		remaining = strings.TrimSpace(remaining)
		if remaining != "" {
			remUpper := strings.ToUpper(remaining)
			for _, op := range []string{"UNION", "INTERSECT", "EXCEPT"} {
				if matchesPrefix(remUpper, []string{op}) {
					rest := strings.TrimSpace(remaining[len(op):])
					restUpper := strings.ToUpper(rest)
					if matchesPrefix(restUpper, []string{"ALL"}) {
						rest = strings.TrimSpace(rest[len("ALL"):])
					} else if matchesPrefix(restUpper, []string{"DISTINCT"}) {
						rest = strings.TrimSpace(rest[len("DISTINCT"):])
					}
					return isTransactionControlStatement(rest)
				}
			}
		}
		return false
	}

	// Unwrap WITH ... <main>
	if matchesPrefix(upper, []string{"WITH"}) {
		remaining, ctes, err := splitWithStatement(trimmed)
		if err != nil {
			return false
		}
		for _, cte := range ctes {
			if isTransactionControlStatement(cte) {
				return true
			}
		}
		return isTransactionControlStatement(remaining)
	}

	for _, stmt := range transactionControlStatements {
		if matchesPrefix(upper, stmt) {
			return true
		}
	}
	return false
}

// isPostgresAttachStatement returns true for ATTACH statements that target a
// PostgreSQL database (via TYPE POSTGRES / postgres_scanner or a postgres://
// connection URI).
func isPostgresAttachStatement(sqlString string) bool {
	trimmed := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sqlString))
	if !matchesPrefix(strings.ToUpper(trimmed), []string{"ATTACH"}) {
		return false
	}
	return pgAttachTypeRegex.MatchString(trimmed) || pgAttachSchemeRegex.MatchString(trimmed)
}

// Some SQL statements are only used for their side effects and should not be shown on the dashboard.
// We ignore case and extra whitespace when matching the statements
func isSideEffect(app *App, sqlString string) bool {
	upper := strings.ToUpper(strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sqlString)))
	for _, stmt := range sideEffectSQLStatements {
		if matchesPrefix(upper, stmt) {
			return true
		}
	}
	return false
}

func matchesPrefix(upperSql string, prefix []string) bool {
	sub := upperSql
	for _, s := range prefix {
		if !strings.HasPrefix(sub, s) {
			return false
		}
		// Check that it's a whole word
		after := sub[len(s):]
		if len(after) > 0 && !isSpace(after[0]) && after[0] != '(' && after[0] != ';' && after[0] != ',' {
			return false
		}
		sub = strings.TrimSpace(after)
	}
	return true
}

// disallowedDashboardFunctions lists DuckDB/SQL functions that are always
// blocked in dashboards (unless explicitly re-enabled via the deprecated
// --allowed-sql-functions flag): DML/attachment on remote databases, dynamic
// SQL execution (which bypasses static SQL validation), session configuration
// mutation (set_config), mutating global/session DuckDB logging, profiling,
// parser, encryption-key, or checkpoint state or writing files on the server
// filesystem, or intentional error raising (which could exfiltrate data through
// error output).
var disallowedDashboardFunctions = []string{
	"postgres_execute",
	"postgres_attach",
	"postgres_configure_pool",
	"mysql_execute",
	"mysql_attach",
	"sqlite_attach",
	"error",
	"set_config",
	"query",
	"json_execute_serialized_sql",
	"enable_logging",
	"disable_logging",
	"truncate_duckdb_logs",
	"enable_profiling",
	"disable_profiling",
	"enable_peg_parser",
	"disable_peg_parser",
	"add_parquet_key",
	"checkpoint",
	"force_checkpoint",
	// TPC-H / TPC-DS data generators overwrite persistent tables and can exhaust shared :memory: RAM.
	"dbgen",
	"dsdgen",
	// DuckLake destructive / mutating maintenance functions.
	"ducklake_expire_snapshots",
	"expire_snapshots",
	"ducklake_cleanup_old_files",
	"cleanup_old_files",
	"ducklake_delete_orphaned_files",
	"delete_orphaned_files",
	"ducklake_merge_adjacent_files",
	"merge_adjacent_files",
	"ducklake_rewrite_data_files",
	"rewrite_data_files",
	"ducklake_flush_inlined_data",
	"flush_inlined_data",
	"ducklake_set_option",
	"set_option",
	shaperBudgetUDFName,
}

// pgSessionVarsDisallowedFunctions lists PostgreSQL read/pushdown functions
// that send arbitrary SQL to PostgreSQL or open new unattached connections
// (bypassing the request's BEGIN READ ONLY transaction and SET LOCAL session
// variables). These are blocked when PostgreSQL session variable propagation
// is enabled, and remain allowed when --no-pg-session-vars is set.
var pgSessionVarsDisallowedFunctions = []string{
	"postgres_query",
	"postgres_scan",
	"postgres_scan_pushdown",
}

// stripStringsAndComments replaces the contents of SQL string literals
// ('...', E'...', $tag$...$tag$) and comments (-- line comments and /* */ block
// comments) with spaces so function-name checks do not false-positive on text
// inside strings or comments (e.g. WHERE msg LIKE '%error(%' or -- handle
// error(s)). Quoted identifiers are kept so "error"(...) is still detected.
// Newlines are preserved.
func stripStringsAndComments(sql string) string {
	var sb strings.Builder
	sb.Grow(len(sql))
	blank := func(s string) {
		for k := 0; k < len(s); k++ {
			if s[k] == '\n' || s[k] == '\r' {
				sb.WriteByte(s[k])
			} else {
				sb.WriteByte(' ')
			}
		}
	}
	for i := 0; i < len(sql); i++ {
		c := sql[i]

		if kind, end, _ := util.SQLQuotedSpan(sql, i); kind != util.SQLQuoteNone {
			if kind == util.SQLQuoteDouble {
				sb.WriteString(sql[i:end])
			} else {
				blank(sql[i:end])
			}
			i = end - 1
			continue
		}

		if end := util.SQLBlockCommentEnd(sql, i); end != i {
			blank(sql[i:end])
			i = end - 1
			continue
		}

		// Line comment: replace through end of line (\n or \r)
		if end := util.SQLLineCommentEnd(sql, i); end != i {
			blank(sql[i:end])
			i = end - 1
			continue
		}

		sb.WriteByte(c)
	}
	return sb.String()
}

var functionNameRegex = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// ParseBlockedDuckDBFunctions parses the comma-separated list of additional
// DuckDB function names that dashboards are not allowed to call.
func ParseBlockedDuckDBFunctions(list string) ([]string, error) {
	var result []string
	seen := map[string]bool{}
	for _, name := range strings.Split(list, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if !functionNameRegex.MatchString(name) {
			return nil, fmt.Errorf("invalid DuckDB function name %q", name)
		}
		if !seen[name] {
			seen[name] = true
			result = append(result, name)
		}
	}
	return result, nil
}

func isSQLSpaceRune(r rune) bool {
	return r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == '\f' || r == '\v' || util.IsDuckDBUnicodeSpace(r)
}

func matchesFunctionCall(lower string, fn string) bool {
	for idx := 0; idx < len(lower); {
		pos := strings.Index(lower[idx:], fn)
		if pos < 0 {
			return false
		}
		pos += idx
		if pos > 0 {
			prev := lower[pos-1]
			if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || prev == '_' {
				idx = pos + len(fn)
				continue
			}
		}
		rest := strings.TrimLeftFunc(lower[pos+len(fn):], isSQLSpaceRune)
		if strings.HasPrefix(rest, "(") {
			return true
		}
		// Handle quoted identifiers: "postgres_query"(
		if strings.HasPrefix(rest, "\"") {
			rest2 := strings.TrimLeftFunc(rest[1:], isSQLSpaceRune)
			if strings.HasPrefix(rest2, "(") {
				return true
			}
		}
		idx = pos + len(fn)
	}
	return false
}

// checkDisallowedFunctionName checks a single parsed function identifier against
// the built-in denylist, PostgreSQL session-variable denylist, and operator-configured
// blocked functions.
func checkDisallowedFunctionName(app *App, rawName string) error {
	name := strings.ToLower(strings.TrimSpace(rawName))
	if name == "" {
		return nil
	}
	for _, fn := range disallowedDashboardFunctions {
		if app.IsSQLFunctionAllowed(fn) {
			continue
		}
		if name == fn {
			if fn == "query" {
				return fmt.Errorf("function %q is not allowed in dashboards (use query_table() for dynamic table names)", fn)
			}
			return fmt.Errorf("function %q is not allowed in dashboards", fn)
		}
	}
	if app == nil || !app.NoPgSessionVars || app.IsPostgres() {
		for _, fn := range pgSessionVarsDisallowedFunctions {
			if app.IsSQLFunctionAllowed(fn) {
				continue
			}
			if name == fn {
				if app != nil && app.IsPostgres() {
					return fmt.Errorf("function %q is not allowed in dashboards in Postgres mode", fn)
				}
				return fmt.Errorf("function %q is not allowed while PostgreSQL session variables are enabled (pass --no-pg-session-vars if you do not use PostgreSQL RLS)", fn)
			}
		}
	}
	if app != nil {
		for _, fn := range app.BlockedDuckDBFunctions {
			normalized := strings.ToLower(strings.TrimSpace(fn))
			if normalized != "" && name == normalized {
				return fmt.Errorf("function %q is not allowed in dashboards", normalized)
			}
		}
	}
	return nil
}

// containsDisallowedFunction reports whether sql calls one of the built-in
// disallowed functions or a function blocked via --blocked-duckdb-functions.
// This is a text check: function names inside string literals are not
// detected, so dynamic SQL functions such as query() must be blocked as well
// for a blocklist to be effective.
func containsDisallowedFunction(app *App, sql string) bool {
	return checkDisallowedFunctions(app, sql) != nil
}

func checkDisallowedFunctions(app *App, sql string) error {
	norm := util.NormalizeSQLUnicodeSpaces(sql)
	lower := strings.ToLower(stripStringsAndComments(norm))
	for _, fn := range disallowedDashboardFunctions {
		if app.IsSQLFunctionAllowed(fn) {
			continue
		}
		if matchesFunctionCall(lower, fn) {
			if fn == "query" {
				return fmt.Errorf("function %q is not allowed in dashboards (use query_table() for dynamic table names)", fn)
			}
			return fmt.Errorf("function %q is not allowed in dashboards", fn)
		}
	}
	if app == nil || !app.NoPgSessionVars || app.IsPostgres() {
		for _, fn := range pgSessionVarsDisallowedFunctions {
			if app.IsSQLFunctionAllowed(fn) {
				continue
			}
			if matchesFunctionCall(lower, fn) {
				if app != nil && app.IsPostgres() {
					return fmt.Errorf("function %q is not allowed in dashboards in Postgres mode", fn)
				}
				return fmt.Errorf("function %q is not allowed while PostgreSQL session variables are enabled (pass --no-pg-session-vars if you do not use PostgreSQL RLS)", fn)
			}
		}
	}
	if app != nil {
		for _, fn := range app.BlockedDuckDBFunctions {
			normalized := strings.ToLower(strings.TrimSpace(fn))
			if normalized == "" {
				continue
			}
			if matchesFunctionCall(lower, normalized) {
				return fmt.Errorf("function %q is not allowed in dashboards", normalized)
			}
		}
	}
	return nil
}

// errDisallowedStatement is returned by CheckStatement and
// ValidateDashboardStatement for statements that are not on the allow-list.
var errDisallowedStatement = errors.New("disallowed SQL statement")

type disallowedStatementError struct {
	reason string
}

func (e *disallowedStatementError) Error() string {
	if e.reason == "" {
		return errDisallowedStatement.Error()
	}
	return fmt.Sprintf("%s: %s", errDisallowedStatement.Error(), e.reason)
}

func (e *disallowedStatementError) Unwrap() error {
	return errDisallowedStatement
}

// checkDashboardStatement wraps ValidateDashboardStatement with a user-facing
// error for query number queryIndex+1 of a dashboard. The returned errors only
// contain the submitted SQL and are safe to show to callers without data access.
func checkDashboardStatement(app *App, queryIndex int, sql string) error {
	err := ValidateDashboardStatement(app, sql)
	if err == nil {
		return nil
	}
	var disallowed *disallowedStatementError
	switch {
	case errors.As(err, &disallowed):
		return fmt.Errorf("Disallowed SQL statement in query %d: %s", queryIndex+1, disallowed.reason)
	case errors.Is(err, errMultipleStatements):
		return fmt.Errorf("Disallowed SQL statement in query %d: DuckDB parses it as more than one statement; check the string quoting", queryIndex+1)
	case errors.Is(err, errNulByte):
		return fmt.Errorf("Disallowed SQL statement in query %d: %s", queryIndex+1, err.Error())
	default:
		return &safeValidationError{msg: fmt.Sprintf("Error in query %d: %s", queryIndex+1, err.Error())}
	}
}

// IsAllowedStatement reports whether sql is a single statement that dashboards
// are allowed to run. See ValidateDashboardStatement.
func IsAllowedStatement(app *App, sql string) bool {
	return ValidateDashboardStatement(app, sql) == nil
}

// CheckStatement is an alias for ValidateDashboardStatement.
func CheckStatement(app *App, sql string) error {
	return ValidateDashboardStatement(app, sql)
}

// ValidateDashboardStatement returns nil if sql is a single statement that
// dashboards are allowed to run. Otherwise it returns a DuckDB parser error,
// errMultipleStatements, or an error wrapping errDisallowedStatement. None of
// these errors contain data beyond the submitted SQL.
func ValidateDashboardStatement(app *App, sql string) error {
	norm := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sql))
	if norm == "" {
		return nil
	}
	// DuckDB executes every statement it is given, while the checks below only
	// inspect the leading statement. Never rely on Shaper's own splitting.
	expandedDynamicPivot, err := checkSingleStatementWithPivotInfo(sql)
	if err != nil {
		return err
	}
	if err := checkDisallowedFunctions(app, norm); err != nil {
		return &disallowedStatementError{reason: err.Error()}
	}
	if err := checkPostgresStateSchemaAccess(app, context.Background(), norm, nil); err != nil {
		return &disallowedStatementError{reason: err.Error()}
	}
	if err := validateAllowedStatementStructure(app, norm); err != nil {
		return &disallowedStatementError{reason: err.Error()}
	}
	// Defense in depth: inspect DuckDB's own parsed AST via json_serialize_sql
	// so lexer/whitespace/quoting differentials cannot hide disallowed function
	// calls or non-SELECT DML statements (e.g. INSERT/UPDATE/DELETE in a WITH).
	isSelect, astFuncs, astErr := inspectSQLAST(sql)
	if astErr != nil {
		return &disallowedStatementError{reason: "failed to parse SQL statement"}
	}
	if isSelect {
		for _, fn := range astFuncs {
			if err := checkDisallowedFunctionName(app, fn); err != nil {
				return &disallowedStatementError{reason: err.Error()}
			}
		}
	} else if !isAllowedNonSelectDashboardStatement(app, norm) && !(expandedDynamicPivot && containsPivotKeyword(norm)) {
		return &disallowedStatementError{reason: "statement is not allowed in dashboards"}
	}
	return nil
}

// isAllowedNonSelectDashboardStatement structurally checks whether an already
// allow-listed statement legitimately does not serialize as a DuckDB SELECT AST
// (side-effect DDL/session statements, EXPLAIN, PIVOT/UNPIVOT, DESCRIBE/DESC,
// SHOW TABLES, SUMMARIZE, including WITH ... PIVOT or parenthesized PIVOT).
func isAllowedNonSelectDashboardStatement(app *App, normSQL string) bool {
	s := strings.TrimSpace(normSQL)
	if s == "" {
		return false
	}
	if isSideEffect(app, s) {
		return true
	}
	upper := strings.ToUpper(s)
	for _, p := range [][]string{
		{"EXPLAIN"},
		{"PIVOT"},
		{"UNPIVOT"},
		{"DESCRIBE"},
		{"DESC"},
		{"SHOW", "TABLES"},
		{"SHOW", "ALL", "TABLES"},
		{"SUMMARIZE"},
	} {
		if matchesPrefix(upper, p) {
			return true
		}
	}
	if matchesPrefix(upper, []string{"WITH"}) {
		remaining, _, err := splitWithStatement(s)
		if err == nil {
			return isAllowedNonSelectDashboardStatement(app, remaining)
		}
	}
	if strings.HasPrefix(s, "(") {
		inner, _, err := splitParenthesized(s)
		if err == nil {
			return isAllowedNonSelectDashboardStatement(app, inner)
		}
	}
	return false
}

func validateAllowedStatementStructure(app *App, sql string) error {
	sql = strings.TrimSpace(sql)
	if sql == "" {
		return nil
	}
	upper := strings.ToUpper(sql)

	// Handle WITH
	if strings.HasPrefix(upper, "WITH") {
		remaining, ctes, err := splitWithStatement(sql)
		if err != nil {
			return fmt.Errorf("statement is not allowed in dashboards")
		}
		for _, cte := range ctes {
			if err := validateAllowedStatementStructure(app, cte); err != nil {
				return err
			}
		}
		return validateAllowedStatementStructure(app, remaining)
	}

	// Handle parenthesized queries like (SELECT 1)
	if strings.HasPrefix(upper, "(") {
		inner, remaining, err := splitParenthesized(sql)
		if err != nil {
			return fmt.Errorf("statement is not allowed in dashboards")
		}
		if err := validateAllowedStatementStructure(app, inner); err != nil {
			return err
		}
		remaining = strings.TrimSpace(remaining)
		if remaining == "" {
			return nil
		}
		remUpper := strings.ToUpper(remaining)
		operators := []string{"UNION", "INTERSECT", "EXCEPT"}
		for _, op := range operators {
			if strings.HasPrefix(remUpper, op) {
				pos := len(op)
				rest := strings.TrimSpace(remaining[pos:])
				restUpper := strings.ToUpper(rest)
				if strings.HasPrefix(restUpper, "ALL") {
					rest = strings.TrimSpace(rest[len("ALL"):])
				} else if strings.HasPrefix(restUpper, "DISTINCT") {
					rest = strings.TrimSpace(rest[len("DISTINCT"):])
				}
				return validateAllowedStatementStructure(app, rest)
			}
		}
		// Also handle ORDER BY, LIMIT etc which can follow a parenthesized query
		if strings.HasPrefix(remUpper, "ORDER") || strings.HasPrefix(remUpper, "LIMIT") || strings.HasPrefix(remUpper, "OFFSET") || strings.HasPrefix(remUpper, "FETCH") {
			return nil // These are reading-only modifiers
		}
		return fmt.Errorf("statement is not allowed in dashboards")
	}

	// Check against side effects
	if isSideEffect(app, sql) {
		if (app == nil || !app.NoPgSessionVars) && isPostgresAttachStatement(sql) {
			return fmt.Errorf("attaching PostgreSQL databases inside dashboards is not allowed while PostgreSQL session variables are enabled (attach PostgreSQL in init-sql or an init task, or pass --no-pg-session-vars)")
		}
		return nil
	}

	// Check against allowed reading statements
	for _, stmt := range allowedDataReadingStatements {
		if matchesPrefix(upper, stmt) {
			// If it's EXPLAIN, check what follows
			if stmt[0] == "EXPLAIN" {
				rest := strings.TrimSpace(sql[len("EXPLAIN"):])
				if rest == "" {
					return nil
				}
				// Handle EXPLAIN ANALYZE
				if strings.HasPrefix(strings.ToUpper(rest), "ANALYZE") {
					rest = strings.TrimSpace(rest[len("ANALYZE"):])
				}
				if rest == "" {
					return nil
				}
				return validateAllowedStatementStructure(app, rest)
			}
			return nil
		}
	}

	return fmt.Errorf("statement is not allowed in dashboards")
}

type extensionStatementInfo struct {
	action      string
	name        string
	rawName     string
	isCommunity bool
	repository  string
}

func parseExtensionStatement(sql string) (*extensionStatementInfo, bool) {
	trimmed := strings.TrimSpace(sql)
	for strings.HasSuffix(trimmed, ";") {
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, ";"))
	}
	if trimmed == "" {
		return nil, false
	}

	upper := strings.ToUpper(trimmed)
	var action string
	var remainder string

	if strings.HasPrefix(upper, "FORCE") {
		rest := strings.TrimSpace(trimmed[len("FORCE"):])
		if strings.HasPrefix(strings.ToUpper(rest), "INSTALL") {
			action = "INSTALL"
			remainder = strings.TrimSpace(rest[len("INSTALL"):])
		} else {
			return nil, false
		}
	} else if strings.HasPrefix(upper, "INSTALL") {
		action = "INSTALL"
		remainder = strings.TrimSpace(trimmed[len("INSTALL"):])
	} else if strings.HasPrefix(upper, "LOAD") {
		action = "LOAD"
		remainder = strings.TrimSpace(trimmed[len("LOAD"):])
	} else {
		return nil, false
	}

	if remainder == "" {
		return nil, false
	}

	name, afterName, err := readToken(remainder)
	if err != nil || name == "" {
		return nil, false
	}

	cleanName := name
	if strings.Contains(cleanName, "/") || strings.Contains(cleanName, "\\") {
		cleanName = filepath.Base(cleanName)
	}
	cleanName = strings.TrimSuffix(cleanName, ".duckdb_extension")
	cleanName = strings.ToLower(cleanName)

	info := &extensionStatementInfo{
		action:  action,
		name:    cleanName,
		rawName: name,
	}

	afterName = strings.TrimSpace(afterName)
	if strings.HasPrefix(strings.ToUpper(afterName), "FROM") {
		afterFrom := strings.TrimSpace(afterName[len("FROM"):])
		repo, _, _ := readToken(afterFrom)
		info.repository = repo
		if strings.EqualFold(repo, "community") {
			info.isCommunity = true
		}
	}

	return info, true
}

func unquoteSQLToken(raw string, kind util.SQLQuoteKind) string {
	switch kind {
	case util.SQLQuoteDouble:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			return strings.ReplaceAll(raw[1:len(raw)-1], `""`, `"`)
		}
	case util.SQLQuoteSingle:
		isEscape := len(raw) >= 3 && (raw[0] == 'E' || raw[0] == 'e') && raw[1] == '\'' && raw[len(raw)-1] == '\''
		if isEscape {
			body := raw[2 : len(raw)-1]
			var sb strings.Builder
			sb.Grow(len(body))
			for i := 0; i < len(body); i++ {
				if body[i] == '\\' && i+1 < len(body) {
					i++
					sb.WriteByte(body[i])
					continue
				}
				if body[i] == '\'' && i+1 < len(body) && body[i+1] == '\'' {
					sb.WriteByte('\'')
					i++
					continue
				}
				sb.WriteByte(body[i])
			}
			return sb.String()
		}
		if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
			return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'")
		}
	case util.SQLQuoteDollar:
		firstEnd := strings.IndexByte(raw[1:], '$')
		if firstEnd >= 0 {
			tagLen := firstEnd + 2
			if len(raw) >= 2*tagLen && raw[len(raw)-tagLen:] == raw[:tagLen] {
				return raw[tagLen : len(raw)-tagLen]
			}
		}
	}
	return raw
}

func readTokenWithDelims(s string, extraDelims string) (token string, remaining string, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", nil
	}

	// Handle E'...' / e'...' escape string literals using util.SQLQuotedSpan.
	if len(s) >= 2 && (s[0] == 'E' || s[0] == 'e') && s[1] == '\'' {
		kind, end, closed := util.SQLQuotedSpan(s, 1)
		if kind != util.SQLQuoteNone {
			if !closed {
				return "", "", fmt.Errorf("unclosed quote")
			}
			return unquoteSQLToken(s[:end], kind), s[end:], nil
		}
	}

	// Handle '...', "...", and $tag$...$tag$ literals consistently with DuckDB's lexer.
	if kind, end, closed := util.SQLQuotedSpan(s, 0); kind != util.SQLQuoteNone {
		if !closed {
			return "", "", fmt.Errorf("unclosed quote")
		}
		return unquoteSQLToken(s[:end], kind), s[end:], nil
	}

	for i := 0; i < len(s); i++ {
		c := s[i]
		if isSpace(c) || c == ';' || c == '(' || c == ')' || strings.IndexByte(extraDelims, c) >= 0 {
			return s[:i], s[i:], nil
		}
	}
	return s, "", nil
}

func readToken(s string) (token string, remaining string, err error) {
	return readTokenWithDelims(s, "")
}

func readAttachOptionToken(s string) (token string, remaining string, err error) {
	return readTokenWithDelims(s, ",=")
}

func ValidateTaskStatement(app *App, sql string) error {
	norm := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sql))
	if norm == "" {
		return nil
	}
	// Ensure DuckDB parses this as a single statement so task restrictions
	// cannot be bypassed by hiding a second statement behind string quoting.
	if err := checkSingleStatement(sql); err != nil {
		return err
	}
	if app != nil && app.IsPostgres() {
		strippedLower := strings.ToLower(stripStringsAndComments(norm))
		for _, fn := range postgresDisallowedTaskFunctions {
			if matchesFunctionCall(strippedLower, fn) {
				return fmt.Errorf("function %q is not allowed in tasks in Postgres mode", fn)
			}
		}
	}
	return validateTaskStatement(app, norm)
}

func validateTaskStatement(app *App, sql string) error {
	sql = strings.TrimSpace(sql)
	if sql == "" {
		return nil
	}
	upper := strings.ToUpper(sql)

	// Handle WITH
	if strings.HasPrefix(upper, "WITH") {
		remaining, ctes, err := splitWithStatement(sql)
		if err != nil {
			return fmt.Errorf("invalid WITH statement: %w", err)
		}
		for _, cte := range ctes {
			if err := validateTaskStatement(app, cte); err != nil {
				return err
			}
		}
		return validateTaskStatement(app, remaining)
	}

	// Handle parenthesized queries like (SELECT 1)
	if strings.HasPrefix(upper, "(") {
		inner, remaining, err := splitParenthesized(sql)
		if err != nil {
			return fmt.Errorf("invalid parenthesized statement: %w", err)
		}
		if err := validateTaskStatement(app, inner); err != nil {
			return err
		}
		remaining = strings.TrimSpace(remaining)
		if remaining == "" {
			return nil
		}
		remUpper := strings.ToUpper(remaining)
		operators := []string{"UNION", "INTERSECT", "EXCEPT"}
		for _, op := range operators {
			if strings.HasPrefix(remUpper, op) {
				pos := len(op)
				rest := strings.TrimSpace(remaining[pos:])
				restUpper := strings.ToUpper(rest)
				if strings.HasPrefix(restUpper, "ALL") {
					rest = strings.TrimSpace(rest[len("ALL"):])
				} else if strings.HasPrefix(restUpper, "DISTINCT") {
					rest = strings.TrimSpace(rest[len("DISTINCT"):])
				}
				return validateTaskStatement(app, rest)
			}
		}
		// Also handle ORDER BY, LIMIT etc which can follow a parenthesized query
		if strings.HasPrefix(remUpper, "ORDER") || strings.HasPrefix(remUpper, "LIMIT") || strings.HasPrefix(remUpper, "OFFSET") || strings.HasPrefix(remUpper, "FETCH") {
			return nil
		}
		return fmt.Errorf("unexpected tokens after parenthesized statement")
	}

	// Unwrap EXPLAIN [ANALYZE] <stmt> so disallowed task statements (e.g. PRAGMA,
	// SET config, disallowed INSTALL/LOAD) cannot be hidden behind EXPLAIN ANALYZE.
	if matchesPrefix(upper, []string{"EXPLAIN"}) {
		rest := strings.TrimSpace(sql[len("EXPLAIN"):])
		if matchesPrefix(strings.ToUpper(rest), []string{"ANALYZE"}) {
			rest = strings.TrimSpace(rest[len("ANALYZE"):])
		}
		if rest == "" {
			return nil
		}
		return validateTaskStatement(app, rest)
	}

	// Block specific statements
	for _, stmt := range disallowedTaskStatements {
		if matchesPrefix(upper, stmt) {
			return fmt.Errorf("Statement not allowed in tasks (%s)", stmt[0])
		}
	}

	// Handle INSTALL/LOAD (including multi-space "FORCE  INSTALL")
	if matchesPrefix(upper, []string{"INSTALL"}) || matchesPrefix(upper, []string{"LOAD"}) || matchesPrefix(upper, []string{"FORCE", "INSTALL"}) {
		extInfo, ok := parseExtensionStatement(sql)
		if !ok {
			return fmt.Errorf("invalid %s statement", strings.Fields(upper)[0])
		}
		if app != nil {
			if app.NoDuckDBCommunityExtensions && extInfo.isCommunity {
				return fmt.Errorf("community extensions are disabled: cannot install %q from community", extInfo.rawName)
			}
			if !app.IsExtensionAllowed(extInfo.name) {
				return fmt.Errorf("extension %q is not allowed", extInfo.rawName)
			}
		}
		return nil
	}

	// Handle ATTACH/DETACH: always allowed in tasks
	if strings.HasPrefix(upper, "ATTACH") || strings.HasPrefix(upper, "DETACH") {
		return nil
	}

	// Handle CREATE SECRET: always allowed in tasks
	if strings.HasPrefix(upper, "CREATE") && matchesPrefix(upper, []string{"CREATE", "SECRET"}) {
		return nil
	}

	// Handle SET config: if it's SET but not SET VARIABLE
	if strings.HasPrefix(upper, "SET") {
		if matchesPrefix(upper, []string{"SET", "VARIABLE"}) {
			return nil
		}
		// Other SET statements (config) are never allowed in tasks
		return fmt.Errorf("Statement not allowed in tasks (SET configuration)")
	}
	// Handle RESET config: if it's RESET but not RESET VARIABLE
	if strings.HasPrefix(upper, "RESET") {
		if matchesPrefix(upper, []string{"RESET", "VARIABLE"}) {
			return nil
		}
		// Other RESET statements (config) are never allowed in tasks
		return fmt.Errorf("Statement not allowed in tasks (RESET configuration)")
	}

	return nil
}

func IsAllowedTaskStatement(app *App, sql string) bool {
	return ValidateTaskStatement(app, sql) == nil
}

// ValidateTaskContentForBackend validates task content against backend-specific rules:
//   - Rejects SCHEDULE_ALL when running without NATS.
//   - In Postgres mode, blocks access to Shaper's own Postgres state schema via attached catalogs.
//   - In Postgres mode with local/:memory: DuckDB, blocks dynamic SQL / local attach functions,
//     local-file ATTACH, CREATE PERSISTENT SECRET, and (for non-init tasks) writes to local DuckDB.
func ValidateTaskContentForBackend(app *App, ctx context.Context, content string, scheduleType string) error {
	if app == nil {
		return nil
	}
	if !app.IsNATSMode() && scheduleType == "all" {
		return fmt.Errorf("SCHEDULE_ALL is not supported without NATS")
	}
	if !app.IsNATSMode() && containsScheduleAllToken(util.NormalizeSQLUnicodeSpaces(content)) {
		return fmt.Errorf("SCHEDULE_ALL is not supported without NATS")
	}
	if !app.IsPostgres() {
		return nil
	}

	cleanContent := util.StripSQLComments(content)
	sqls, err := util.SplitSQLQueries(cleanContent)
	if err != nil {
		return fmt.Errorf("failed to parse task SQL: %w", err)
	}

	localCatalog := strings.ToLower(app.GetInternalDBName())
	if localCatalog == "" {
		localCatalog = "memory"
	}
	currentCatalog := localCatalog

	remoteCatalogs, localCatalogs, pgCatalogs := getDuckDBCatalogClassification(ctx, app, localCatalog)
	enforceLocalWriteGuard := !IsRemoteDuckDBDSN(app.DuckDBDSN)
	isInitTask := scheduleType == "init"

	for _, stmt := range sqls {
		trimmed := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(stmt))
		if trimmed == "" {
			continue
		}
		upper := strings.ToUpper(trimmed)

		// Unwrap EXPLAIN [ANALYZE] [(options...)] so EXPLAIN ANALYZE ATTACH/DETACH/USE cannot bypass checks.
		unwrapped := trimmed
		wasExplain := false
		if matchesPrefix(upper, []string{"EXPLAIN"}) {
			wasExplain = true
			unwrapped = unwrapExplainStatement(trimmed)
		}
		unwrappedUpper := strings.ToUpper(unwrapped)

		// Block references to Shaper's own Postgres state schema via attached Postgres catalogs.
		if err := checkPostgresStateSchemaAccess(app, ctx, trimmed, pgCatalogs); err != nil {
			return err
		}

		// Block dynamic SQL, extension attach/execute/query, and data-generator functions in all Postgres mode tasks.
		strippedLower := strings.ToLower(stripStringsAndComments(trimmed))
		for _, fn := range postgresDisallowedTaskFunctions {
			if matchesFunctionCall(strippedLower, fn) {
				return fmt.Errorf("function %q is not allowed in tasks in Postgres mode", fn)
			}
		}

		protectedSchema := strings.ToLower(strings.TrimSpace(app.PostgresSchema))
		if protectedSchema == "" {
			protectedSchema = DefaultPostgresSchema
		}

		if enforceLocalWriteGuard {
			// Reject persistent secrets written to local container disk in Postgres mode.
			if matchesPrefix(unwrappedUpper, []string{"CREATE", "PERSISTENT", "SECRET"}) ||
				matchesPrefix(unwrappedUpper, []string{"CREATE", "OR", "REPLACE", "PERSISTENT", "SECRET"}) {
				return fmt.Errorf("CREATE PERSISTENT SECRET is not supported in Postgres mode; use CREATE SECRET (in-memory) instead")
			}

			// Validate ATTACH statements: reject attaching local files, :memory:, or SQLite in Postgres tasks,
			// and record aliases of attached remote databases so subsequent writes to them are allowed.
			if matchesPrefix(unwrappedUpper, []string{"ATTACH"}) {
				if wasExplain {
					return fmt.Errorf("EXPLAIN with ATTACH is not allowed in Postgres mode tasks")
				}
				alias, attachType, err := validateTaskAttachForPostgres(trimmed, localCatalogs, protectedSchema)
				if err != nil {
					return err
				}
				if alias != "" {
					lowerAlias := strings.ToLower(alias)
					remoteCatalogs[lowerAlias] = true
					if attachType == "postgres" || attachType == "postgresql" || attachType == "postgres_scanner" {
						pgCatalogs[lowerAlias] = true
					}
				}
				continue
			}

			// Track DETACH [DATABASE] [IF EXISTS] <alias> so detached aliases cannot be reused to bypass local checks.
			if matchesPrefix(unwrappedUpper, []string{"DETACH"}) {
				if wasExplain {
					return fmt.Errorf("EXPLAIN with DETACH is not allowed in Postgres mode tasks")
				}
				if alias := parseDetachAlias(trimmed); alias != "" {
					lowerAlias := strings.ToLower(alias)
					delete(remoteCatalogs, lowerAlias)
					delete(pgCatalogs, lowerAlias)
					if currentCatalog == lowerAlias {
						currentCatalog = localCatalog
					}
				}
				continue
			}

			// Track USE <catalog>[.<schema>]
			if matchesPrefix(unwrappedUpper, []string{"USE"}) {
				if wasExplain {
					return fmt.Errorf("EXPLAIN with USE is not allowed in Postgres mode tasks")
				}
				rest := strings.TrimSpace(trimmed[len("USE"):])
				tok, _, err := readQualifiedIdentifier(rest)
				if err == nil && len(tok) > 0 {
					cand := strings.ToLower(tok[0])
					if cand == "temp" {
						currentCatalog = "temp"
					} else if remoteCatalogs[cand] && !localCatalogs[cand] {
						currentCatalog = cand
					} else {
						// Fail closed on USE main, USE memory, USE local_db, or unknown schemas/catalogs.
						currentCatalog = localCatalog
					}
				}
				continue
			}

			if isInitTask {
				continue
			}

			// Check whether non-init statement writes to local DuckDB
			target, isWrite := extractWriteTarget(trimmed)
			if !isWrite {
				continue
			}
			targetCatalog := resolveWriteTargetCatalog(target, currentCatalog, localCatalog, remoteCatalogs, localCatalogs)
			if targetCatalog == "temp" {
				continue
			}
			if targetCatalog == "" || localCatalogs[targetCatalog] || !remoteCatalogs[targetCatalog] {
				return fmt.Errorf("writing to local DuckDB is not supported in Postgres mode; target an attached remote database or use a TEMP table")
			}
		} else if matchesPrefix(unwrappedUpper, []string{"ATTACH"}) {
			if wasExplain {
				return fmt.Errorf("EXPLAIN with ATTACH is not allowed in Postgres mode tasks")
			}
			alias, attachType, err := validateTaskAttachForPostgres(trimmed, localCatalogs, protectedSchema)
			if err != nil {
				return err
			}
			if alias != "" && (attachType == "postgres" || attachType == "postgresql" || attachType == "postgres_scanner") {
				pgCatalogs[strings.ToLower(alias)] = true
			}
		}
	}
	return nil
}

func unwrapExplainStatement(stmt string) string {
	rest := strings.TrimSpace(stmt[len("EXPLAIN"):])
	for {
		if matchesPrefix(strings.ToUpper(rest), []string{"ANALYZE"}) {
			rest = strings.TrimSpace(rest[len("ANALYZE"):])
			continue
		}
		if strings.HasPrefix(rest, "(") {
			endParen, err := findClosingParen(rest, 0)
			if err != nil {
				return rest
			}
			rest = strings.TrimSpace(rest[endParen+1:])
			continue
		}
		break
	}
	return rest
}

// checkPostgresStateSchemaAccess blocks DuckDB SQL from referencing Shaper's own PostgreSQL state
// schema (e.g. `pgdb.shaper.kv_store`) via an attached PostgreSQL catalog in Postgres mode.
func checkPostgresStateSchemaAccess(app *App, ctx context.Context, sql string, extraPGCatalogs map[string]bool) error {
	if app == nil || !app.IsPostgres() {
		return nil
	}
	protectedSchema := strings.ToLower(strings.TrimSpace(app.PostgresSchema))
	if protectedSchema == "" {
		protectedSchema = DefaultPostgresSchema
	}
	pgCatalogs := make(map[string]bool)
	for k, v := range extraPGCatalogs {
		if v {
			pgCatalogs[strings.ToLower(k)] = true
		}
	}
	if app.DuckDB != nil {
		_, _, livePG := getDuckDBCatalogClassification(ctx, app, "")
		for k, v := range livePG {
			if v {
				pgCatalogs[k] = true
			}
		}
	}
	if len(pgCatalogs) == 0 {
		return nil
	}

	norm := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sql))
	stripped := stripStringsAndComments(norm)
	strippedLower := strings.ToLower(stripped)

	// Block query_table() when Postgres catalogs are attached in Postgres mode:
	// table names are passed as string literals or dynamic expressions, which cannot
	// be statically verified against Shaper's protected state schema.
	if matchesFunctionCall(strippedLower, "query_table") {
		return fmt.Errorf("function \"query_table\" is not allowed when PostgreSQL catalogs are attached in Postgres mode")
	}

	// Block COPY FROM DATABASE <pgCatalog> which copies all schemas including the state schema.
	unwrapped := norm
	if matchesPrefix(strings.ToUpper(unwrapped), []string{"EXPLAIN"}) {
		unwrapped = unwrapExplainStatement(unwrapped)
	}
	if matchesPrefix(strings.ToUpper(unwrapped), []string{"COPY", "FROM", "DATABASE"}) {
		rest := skipPrefixTokens(unwrapped, 3)
		srcCat, _, tokErr := readToken(rest)
		if tokErr == nil && pgCatalogs[strings.ToLower(srcCat)] {
			return fmt.Errorf("COPY FROM DATABASE on an attached PostgreSQL catalog is not allowed in Postgres mode")
		}
	}

	for i := 0; i < len(stripped); i++ {
		if stripped[i] != '.' {
			continue
		}
		// Extract identifier immediately before '.'
		leftEnd := i
		for leftEnd > 0 && isSpace(stripped[leftEnd-1]) {
			leftEnd--
		}
		if leftEnd == 0 {
			continue
		}
		var leftIdent string
		if stripped[leftEnd-1] == '"' {
			// Scan backwards to opening quote
			qStart := leftEnd - 2
			for qStart >= 0 {
				if stripped[qStart] == '"' {
					if qStart > 0 && stripped[qStart-1] == '"' {
						qStart -= 2
						continue
					}
					break
				}
				qStart--
			}
			if qStart < 0 {
				continue
			}
			leftIdent = strings.ToLower(strings.ReplaceAll(stripped[qStart+1:leftEnd-1], `""`, `"`))
		} else {
			lStart := leftEnd
			for lStart > 0 {
				c := stripped[lStart-1]
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
					lStart--
				} else {
					break
				}
			}
			leftIdent = strings.ToLower(stripped[lStart:leftEnd])
		}
		// Block 2-part `<protectedSchema>.<table>` references (prevents `USE <pgCatalog>; SELECT * FROM shaper.kv_store;`).
		if leftIdent == protectedSchema {
			return fmt.Errorf("accessing Shaper's Postgres state schema %q via DuckDB SQL is not allowed", protectedSchema)
		}
		if !pgCatalogs[leftIdent] {
			continue
		}
		// Extract identifier immediately after '.'
		rightStart := i + 1
		for rightStart < len(stripped) && isSpace(stripped[rightStart]) {
			rightStart++
		}
		if rightStart >= len(stripped) {
			continue
		}
		tok, _, err := readQualifiedIdentifier(stripped[rightStart:])
		if err == nil && len(tok) > 0 && strings.EqualFold(tok[0], protectedSchema) {
			return fmt.Errorf("accessing Shaper's Postgres state schema %q via DuckDB SQL is not allowed", protectedSchema)
		}
	}
	return nil
}

var (
	scheduleAllWordRegex            = regexp.MustCompile(`(?i)\bSCHEDULE_ALL\b`)
	postgresDisallowedTaskFunctions = []string{
		"query",
		"json_execute_serialized_sql",
		"sqlite_attach",
		"postgres_attach",
		"mysql_attach",
		"postgres_execute",
		"postgres_query",
		"postgres_scan",
		"postgres_scan_pushdown",
		"dbgen",
		"dsdgen",
	}
	remoteAttachTypes = map[string]bool{
		"postgres":         true,
		"postgresql":       true,
		"postgres_scanner": true,
		"mysql":            true,
		"mysql_scanner":    true,
		"bigquery":         true,
		"snowflake":        true,
		"iceberg":          true,
		"unity_catalog":    true,
		"glue":             true,
		"motherduck":       true,
	}
	localAttachTypes = map[string]bool{
		"sqlite":         true,
		"sqlite3":        true,
		"sqlite_scanner": true,
		"duckdb":         true,
	}
)

func containsScheduleAllToken(sql string) bool {
	return scheduleAllWordRegex.MatchString(stripStringsAndComments(sql))
}

func parseDetachAlias(stmt string) string {
	rest := strings.TrimSpace(stmt[len("DETACH"):])
	for {
		u := strings.ToUpper(rest)
		if matchesPrefix(u, []string{"DATABASE"}) {
			rest = skipPrefixTokens(rest, 1)
			continue
		}
		if matchesPrefix(u, []string{"IF", "EXISTS"}) {
			rest = skipPrefixTokens(rest, 2)
			continue
		}
		break
	}
	tok, _, err := readToken(rest)
	if err != nil {
		return ""
	}
	return tok
}

// advancePastTopLevelComma returns the substring after the next top-level ',' in s,
// ignoring commas inside string/identifier literals or nested parentheses/brackets.
func advancePastTopLevelComma(s string) (string, bool) {
	depthParen := 0
	depthBracket := 0
	for i := 0; i < len(s); i++ {
		if kind, end, _ := util.SQLQuotedSpan(s, i); kind != util.SQLQuoteNone {
			i = end - 1
			continue
		}
		switch s[i] {
		case '(':
			depthParen++
		case ')':
			if depthParen > 0 {
				depthParen--
			}
		case '[':
			depthBracket++
		case ']':
			if depthBracket > 0 {
				depthBracket--
			}
		case ',':
			if depthParen == 0 && depthBracket == 0 {
				return strings.TrimSpace(s[i+1:]), true
			}
		}
	}
	return "", false
}

// extractAttachOptions parses the parenthesized options block `(...)` of an ATTACH statement
// and returns the normalized lowercase TYPE and SCHEMA option values.
func extractAttachOptions(afterAlias string) (attachType string, attachSchema string, err error) {
	rest := strings.TrimSpace(afterAlias)
	if !strings.HasPrefix(rest, "(") {
		return "", "", nil
	}
	endParen, err := findClosingParen(rest, 0)
	if err != nil {
		return "", "", fmt.Errorf("invalid ATTACH options: %w", err)
	}
	opts := strings.TrimSpace(rest[1:endParen])
	for opts != "" {
		// Read option key (stopping on whitespace, ',', '=', ';', '(', ')')
		key, rem, err := readAttachOptionToken(opts)
		if err != nil {
			return "", "", fmt.Errorf("invalid ATTACH option: %w", err)
		}
		rem = strings.TrimSpace(rem)
		if strings.HasPrefix(rem, ",") {
			opts = strings.TrimSpace(rem[1:])
			continue
		}
		// Optional '=' separator
		if strings.HasPrefix(rem, "=") {
			rem = strings.TrimSpace(rem[1:])
		}
		// Read option value (if present before comma)
		var val string
		if rem != "" && !strings.HasPrefix(rem, ",") {
			val, rem, err = readAttachOptionToken(rem)
			if err != nil {
				return "", "", fmt.Errorf("invalid ATTACH option value: %w", err)
			}
			rem = strings.TrimSpace(rem)
		}
		if strings.EqualFold(key, "TYPE") {
			attachType = strings.ToLower(strings.TrimSpace(val))
		} else if strings.EqualFold(key, "SCHEMA") {
			attachSchema = strings.ToLower(strings.TrimSpace(val))
		}
		if next, ok := advancePastTopLevelComma(rem); ok {
			opts = next
		} else {
			break
		}
	}
	return attachType, attachSchema, nil
}

func dsnReferencesProtectedSchema(dsn string, protectedSchema string) bool {
	if protectedSchema == "" || dsn == "" {
		return false
	}
	decoded, err := url.QueryUnescape(dsn)
	if err != nil {
		decoded = dsn
	}
	lower := strings.ToLower(decoded)
	if !strings.Contains(lower, "search_path") {
		return false
	}
	// Check if protectedSchema appears as a whole identifier token anywhere in the search_path option.
	re := regexp.MustCompile(`(?i)\bsearch_path\b[^\s&;'"]*`)
	for _, match := range re.FindAllString(lower, -1) {
		if regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])` + regexp.QuoteMeta(protectedSchema) + `(?:$|[^a-z0-9_])`).MatchString(match) {
			return true
		}
	}
	// Also handle libpq options='-c search_path=shaper' with spaces inside options value.
	reOpts := regexp.MustCompile(`(?i)search_path\s*=\s*['"]?([^&;']+)`)
	for _, sub := range reOpts.FindAllStringSubmatch(lower, -1) {
		if len(sub) > 1 && regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])`+regexp.QuoteMeta(protectedSchema)+`(?:$|[^a-z0-9_])`).MatchString(sub[1]) {
			return true
		}
	}
	return false
}

// validateTaskAttachForPostgres rejects ATTACH statements that target local files, :memory:,
// or SQLite in Postgres mode tasks, enforces explicit aliases and state-schema isolation on
// PostgreSQL attaches, and returns the attached alias and normalized TYPE when remote.
func validateTaskAttachForPostgres(stmt string, localCatalogs map[string]bool, protectedSchema string) (string, string, error) {
	if protectedSchema == "" {
		protectedSchema = DefaultPostgresSchema
	}
	rest := strings.TrimSpace(stmt[len("ATTACH"):])
	// Accept OR REPLACE, DATABASE, IF NOT EXISTS in any order per DuckDB grammar.
	for {
		u := strings.ToUpper(rest)
		if matchesPrefix(u, []string{"OR", "REPLACE"}) {
			rest = skipPrefixTokens(rest, 2)
			continue
		}
		if matchesPrefix(u, []string{"IF", "NOT", "EXISTS"}) {
			rest = skipPrefixTokens(rest, 3)
			continue
		}
		if matchesPrefix(u, []string{"DATABASE"}) {
			rest = skipPrefixTokens(rest, 1)
			continue
		}
		break
	}
	targetDSN, afterTarget, err := readToken(rest)
	if err != nil {
		return "", "", fmt.Errorf("invalid ATTACH statement: %w", err)
	}

	alias := ""
	afterAlias := strings.TrimSpace(afterTarget)
	if matchesPrefix(strings.ToUpper(afterAlias), []string{"AS"}) {
		afterAs := skipPrefixTokens(afterAlias, 1)
		a, rem, aErr := readToken(afterAs)
		if aErr != nil {
			return "", "", fmt.Errorf("invalid ATTACH alias: %w", aErr)
		}
		alias = a
		afterAlias = strings.TrimSpace(rem)
	}

	if alias != "" {
		lowerAlias := strings.ToLower(alias)
		if lowerAlias == "main" || lowerAlias == "temp" || localCatalogs[lowerAlias] {
			return "", "", fmt.Errorf("cannot attach database using reserved catalog name %q in Postgres mode", alias)
		}
	}

	attachType, attachSchema, err := extractAttachOptions(afterAlias)
	if err != nil {
		return "", "", err
	}

	isPostgresTarget := attachType == "postgres" || attachType == "postgresql" || attachType == "postgres_scanner" || pgAttachSchemeRegex.MatchString(targetDSN)
	if isPostgresTarget {
		if alias == "" {
			return "", "", fmt.Errorf("PostgreSQL ATTACH in Postgres mode tasks must specify an explicit AS <alias>")
		}
		if strings.EqualFold(attachSchema, protectedSchema) || dsnReferencesProtectedSchema(targetDSN, protectedSchema) {
			return "", "", fmt.Errorf("attaching Shaper's Postgres state schema %q is not allowed", protectedSchema)
		}
		if attachType == "" {
			attachType = "postgres"
		}
	}

	if localAttachTypes[attachType] {
		if attachType == "duckdb" && util.IsRemoteDuckDBDSN(targetDSN) {
			return alias, attachType, nil
		}
		return "", "", fmt.Errorf("attaching local DuckDB or SQLite databases is not supported in Postgres mode tasks")
	}
	if remoteAttachTypes[attachType] {
		return alias, attachType, nil
	}
	if attachType == "ducklake" {
		if util.IsRemoteDuckDBDSN(targetDSN) || util.IsRemoteDuckDBDSN("ducklake:"+targetDSN) {
			return alias, attachType, nil
		}
		return "", "", fmt.Errorf("attaching local DuckLake databases is not supported in Postgres mode tasks")
	}
	if attachType == "" && util.IsRemoteDuckDBDSN(targetDSN) {
		return alias, attachType, nil
	}
	return "", "", fmt.Errorf("attaching local DuckDB databases is not supported in Postgres mode tasks; attach a remote database instead")
}

func getDuckDBCatalogClassification(ctx context.Context, app *App, localCatalog string) (remote map[string]bool, local map[string]bool, pgCatalogs map[string]bool) {
	remote = make(map[string]bool)
	pgCatalogs = make(map[string]bool)
	local = map[string]bool{
		"memory": true,
		"system": true,
		"main":   true,
	}
	if localCatalog != "" {
		local[localCatalog] = true
	}
	if app == nil {
		return remote, local, pgCatalogs
	}
	ddb := app.DuckDB
	if ddb == nil {
		rt := app.rt()
		rt.duckDBInitMu.Lock()
		ddb = rt.lazyDuckDB
		rt.duckDBInitMu.Unlock()
	}
	if ddb == nil {
		return remote, local, pgCatalogs
	}
	type dbRow struct {
		Name     string  `db:"database_name"`
		Type     string  `db:"type"`
		Path     *string `db:"path"`
		Internal bool    `db:"internal"`
	}
	var rows []dbRow
	if err := ddb.SelectContext(ctx, &rows, `SELECT database_name, type, path, internal FROM duckdb_databases()`); err != nil {
		return remote, local, pgCatalogs
	}
	for _, r := range rows {
		name := strings.ToLower(r.Name)
		if r.Internal {
			if name != "temp" {
				local[name] = true
			}
			continue
		}
		t := strings.ToLower(r.Type)
		p := ""
		if r.Path != nil {
			p = *r.Path
		}
		switch t {
		case "sqlite", "sqlite3":
			local[name] = true
		case "duckdb":
			if IsRemoteDuckDBDSN(p) {
				remote[name] = true
			} else {
				local[name] = true
			}
		case "ducklake":
			if IsRemoteDuckDBDSN(p) || IsRemoteDuckDBDSN("ducklake:"+p) {
				remote[name] = true
			} else {
				local[name] = true
			}
		case "postgres", "postgresql", "postgres_scanner":
			remote[name] = true
			pgCatalogs[name] = true
		default:
			remote[name] = true
		}
	}
	return remote, local, pgCatalogs
}

func resolveWriteTargetCatalog(parts []string, currentCatalog, localCatalog string, remoteCatalogs, localCatalogs map[string]bool) string {
	switch len(parts) {
	case 0, 1:
		return currentCatalog
	case 2:
		first := strings.ToLower(parts[0])
		if first == "temp" {
			return "temp"
		}
		if localCatalogs[first] {
			return localCatalog
		}
		if remoteCatalogs[first] {
			return first
		}
		// Any other 2-part name (e.g. main.t or custom_schema.t) is a schema-qualified table in currentCatalog.
		return currentCatalog
	default:
		first := strings.ToLower(parts[0])
		if first == "temp" {
			return "temp"
		}
		if localCatalogs[first] {
			return localCatalog
		}
		if remoteCatalogs[first] {
			return first
		}
		return localCatalog
	}
}

// extractWriteTarget parses DDL/DML write statements and returns the target identifier parts
// ([catalog, schema, name]) and whether this statement mutates persistent database state.
func extractWriteTarget(stmt string) ([]string, bool) {
	s := strings.TrimSpace(stmt)
	upper := strings.ToUpper(s)

	// Unwrap EXPLAIN [ANALYZE] [(options...)] <stmt> (DuckDB executes DML/DDL under EXPLAIN ANALYZE / EXPLAIN (ANALYZE)).
	if matchesPrefix(upper, []string{"EXPLAIN"}) {
		rest := strings.TrimSpace(s[len("EXPLAIN"):])
		for {
			if matchesPrefix(strings.ToUpper(rest), []string{"ANALYZE"}) {
				rest = strings.TrimSpace(rest[len("ANALYZE"):])
				continue
			}
			if strings.HasPrefix(rest, "(") {
				endParen, err := findClosingParen(rest, 0)
				if err != nil {
					return nil, true
				}
				rest = strings.TrimSpace(rest[endParen+1:])
				continue
			}
			break
		}
		if rest != "" {
			return extractWriteTarget(rest)
		}
	}

	// Unwrap parenthesized statements like (INSERT INTO ...)
	if strings.HasPrefix(s, "(") {
		inner, _, err := splitParenthesized(s)
		if err != nil {
			return nil, true
		}
		if target, isWrite := extractWriteTarget(inner); isWrite {
			return target, true
		}
	}

	// Unwrap leading WITH ... <main>; inspect CTE bodies too (data-modifying CTEs) and fail closed on parse error.
	if matchesPrefix(upper, []string{"WITH"}) {
		rem, ctes, err := splitWithStatement(s)
		if err != nil {
			return nil, true
		}
		for _, cte := range ctes {
			if target, isWrite := extractWriteTarget(cte); isWrite {
				return target, true
			}
		}
		s = strings.TrimSpace(rem)
		upper = strings.ToUpper(s)
	}

	// CREATE [OR REPLACE] [TEMP|TEMPORARY] [UNLOGGED] [UNIQUE] [RECURSIVE] [TABLE|VIEW|SEQUENCE|INDEX|MACRO|FUNCTION|TYPE|SCHEMA] [IF NOT EXISTS] <target>
	if matchesPrefix(upper, []string{"CREATE"}) {
		rest := strings.TrimSpace(s[len("CREATE"):])
		restUpper := strings.ToUpper(rest)
		if matchesPrefix(restUpper, []string{"OR", "REPLACE"}) {
			rest = skipPrefixTokens(rest, 2)
			restUpper = strings.ToUpper(rest)
		}
		// TEMP / TEMPORARY objects are per-connection and allowed
		if matchesPrefix(restUpper, []string{"TEMP"}) || matchesPrefix(restUpper, []string{"TEMPORARY"}) {
			return nil, false
		}
		// CREATE [PERSISTENT] SECRET is allowed (PERSISTENT SECRET is separately rejected in Postgres mode)
		if matchesPrefix(restUpper, []string{"SECRET"}) || matchesPrefix(restUpper, []string{"PERSISTENT", "SECRET"}) {
			return nil, false
		}
		for {
			if matchesPrefix(restUpper, []string{"UNLOGGED"}) ||
				matchesPrefix(restUpper, []string{"UNIQUE"}) ||
				matchesPrefix(restUpper, []string{"RECURSIVE"}) {
				rest = skipPrefixTokens(rest, 1)
				restUpper = strings.ToUpper(rest)
				continue
			}
			break
		}
		objTypes := [][]string{
			{"TABLE"},
			{"VIEW"},
			{"SEQUENCE"},
			{"INDEX"},
			{"MACRO"},
			{"FUNCTION"},
			{"TYPE"},
			{"SCHEMA"},
		}
		matchedObj := ""
		for _, ot := range objTypes {
			if matchesPrefix(restUpper, ot) {
				rest = skipPrefixTokens(rest, len(ot))
				restUpper = strings.ToUpper(rest)
				matchedObj = ot[0]
				break
			}
		}
		if matchedObj == "" {
			// Fail closed on any unrecognized CREATE statement modifier or object type.
			return nil, true
		}
		if matchesPrefix(restUpper, []string{"IF", "NOT", "EXISTS"}) {
			rest = skipPrefixTokens(rest, 3)
			restUpper = strings.ToUpper(rest)
		}
		// CREATE [UNIQUE] INDEX [IF NOT EXISTS] [<index_name>] ON <table_target> (...)
		if matchedObj == "INDEX" {
			if !matchesPrefix(restUpper, []string{"ON"}) {
				// Skip index name token
				rest = skipPrefixTokens(rest, 1)
				restUpper = strings.ToUpper(rest)
			}
			if matchesPrefix(restUpper, []string{"ON"}) {
				rest = skipPrefixTokens(rest, 1)
			}
		}
		parts, _, err := readQualifiedIdentifier(rest)
		if err != nil {
			return nil, true
		}
		return parts, true
	}

	// IMPORT DATABASE '<dir>' imports tables into the current catalog.
	if matchesPrefix(upper, []string{"IMPORT", "DATABASE"}) {
		return nil, true
	}

	// COPY FROM DATABASE <src> TO <dst> writes into <dst> catalog.
	// COPY <target> [(col1, ...)] FROM <source> writes into <target> table.
	// COPY <source> TO <file> is an export and does not mutate DuckDB tables.
	if matchesPrefix(upper, []string{"COPY"}) {
		rest := strings.TrimSpace(s[len("COPY"):])
		if matchesPrefix(strings.ToUpper(rest), []string{"FROM", "DATABASE"}) {
			afterFromDB := skipPrefixTokens(rest, 2)
			// Skip <src>
			_, afterSrc, err := readQualifiedIdentifier(afterFromDB)
			if err != nil {
				return nil, true
			}
			afterSrc = strings.TrimSpace(afterSrc)
			if matchesPrefix(strings.ToUpper(afterSrc), []string{"TO"}) {
				afterTo := skipPrefixTokens(afterSrc, 1)
				dstParts, _, dstErr := readQualifiedIdentifier(afterTo)
				if dstErr != nil || len(dstParts) == 0 {
					return nil, true
				}
				// Qualify 1-part catalog target as [catalog, "", ""] so resolveWriteTargetCatalog checks the catalog name.
				return []string{dstParts[0], "", ""}, true
			}
			return nil, true
		}
		if strings.HasPrefix(rest, "(") {
			return nil, false
		}
		parts, afterTarget, err := readQualifiedIdentifier(rest)
		if err != nil || len(parts) == 0 {
			return nil, false
		}
		after := strings.TrimSpace(afterTarget)
		if strings.HasPrefix(after, "(") {
			if endParen, pErr := findClosingParen(after, 0); pErr == nil {
				after = strings.TrimSpace(after[endParen+1:])
			}
		}
		if matchesPrefix(strings.ToUpper(after), []string{"FROM"}) {
			return parts, true
		}
		return nil, false
	}

	// INSERT [OR REPLACE|OR IGNORE] INTO <target>
	if matchesPrefix(upper, []string{"INSERT"}) {
		rest := strings.TrimSpace(s[len("INSERT"):])
		restUpper := strings.ToUpper(rest)
		if matchesPrefix(restUpper, []string{"OR", "REPLACE"}) || matchesPrefix(restUpper, []string{"OR", "IGNORE"}) {
			rest = skipPrefixTokens(rest, 2)
			restUpper = strings.ToUpper(rest)
		}
		if matchesPrefix(restUpper, []string{"INTO"}) {
			rest = skipPrefixTokens(rest, 1)
		}
		parts, _, _ := readQualifiedIdentifier(rest)
		return parts, true
	}

	// UPDATE <target>
	if matchesPrefix(upper, []string{"UPDATE"}) {
		rest := strings.TrimSpace(s[len("UPDATE"):])
		parts, _, _ := readQualifiedIdentifier(rest)
		return parts, true
	}

	// DELETE FROM <target>
	if matchesPrefix(upper, []string{"DELETE"}) {
		rest := strings.TrimSpace(s[len("DELETE"):])
		if matchesPrefix(strings.ToUpper(rest), []string{"FROM"}) {
			rest = skipPrefixTokens(rest, 1)
		}
		parts, _, _ := readQualifiedIdentifier(rest)
		return parts, true
	}

	// MERGE INTO <target>
	if matchesPrefix(upper, []string{"MERGE"}) {
		rest := strings.TrimSpace(s[len("MERGE"):])
		if matchesPrefix(strings.ToUpper(rest), []string{"INTO"}) {
			rest = skipPrefixTokens(rest, 1)
		}
		parts, _, _ := readQualifiedIdentifier(rest)
		return parts, true
	}

	// TRUNCATE [TABLE] <target>
	if matchesPrefix(upper, []string{"TRUNCATE"}) {
		rest := strings.TrimSpace(s[len("TRUNCATE"):])
		if matchesPrefix(strings.ToUpper(rest), []string{"TABLE"}) {
			rest = skipPrefixTokens(rest, 1)
		}
		parts, _, _ := readQualifiedIdentifier(rest)
		return parts, true
	}

	// ALTER [TABLE|VIEW|SEQUENCE] [IF EXISTS] <target>
	if matchesPrefix(upper, []string{"ALTER"}) {
		rest := strings.TrimSpace(s[len("ALTER"):])
		restUpper := strings.ToUpper(rest)
		for _, ot := range []string{"TABLE", "VIEW", "SEQUENCE"} {
			if matchesPrefix(restUpper, []string{ot}) {
				rest = skipPrefixTokens(rest, 1)
				restUpper = strings.ToUpper(rest)
				break
			}
		}
		if matchesPrefix(restUpper, []string{"IF", "EXISTS"}) {
			rest = skipPrefixTokens(rest, 2)
		}
		parts, _, _ := readQualifiedIdentifier(rest)
		return parts, true
	}

	// DROP [TABLE|VIEW|SEQUENCE|INDEX|MACRO|FUNCTION|TYPE|SCHEMA] [IF EXISTS] <target>
	if matchesPrefix(upper, []string{"DROP"}) {
		rest := strings.TrimSpace(s[len("DROP"):])
		restUpper := strings.ToUpper(rest)
		if matchesPrefix(restUpper, []string{"SECRET"}) || matchesPrefix(restUpper, []string{"PERSISTENT", "SECRET"}) || matchesPrefix(restUpper, []string{"TEMPORARY", "SECRET"}) {
			return nil, false
		}
		for _, ot := range []string{"TABLE", "VIEW", "SEQUENCE", "INDEX", "MACRO", "FUNCTION", "TYPE", "SCHEMA"} {
			if matchesPrefix(restUpper, []string{ot}) {
				rest = skipPrefixTokens(rest, 1)
				restUpper = strings.ToUpper(rest)
				break
			}
		}
		if matchesPrefix(restUpper, []string{"IF", "EXISTS"}) {
			rest = skipPrefixTokens(rest, 2)
		}
		parts, _, _ := readQualifiedIdentifier(rest)
		return parts, true
	}

	// COMMENT ON [TABLE|VIEW|COLUMN|INDEX|SEQUENCE|MACRO|FUNCTION|TYPE|SCHEMA] <target> IS ...
	if matchesPrefix(upper, []string{"COMMENT", "ON"}) {
		rest := skipPrefixTokens(s, 2)
		restUpper := strings.ToUpper(rest)
		for _, ot := range []string{"TABLE", "VIEW", "COLUMN", "INDEX", "SEQUENCE", "MACRO", "FUNCTION", "TYPE", "SCHEMA"} {
			if matchesPrefix(restUpper, []string{ot}) {
				rest = skipPrefixTokens(rest, 1)
				break
			}
		}
		parts, _, err := readQualifiedIdentifier(rest)
		if err != nil {
			return nil, true
		}
		return parts, true
	}

	return nil, false
}

func skipPrefixTokens(s string, count int) string {
	cur := strings.TrimSpace(s)
	for i := 0; i < count; i++ {
		_, rem, err := readToken(cur)
		if err != nil {
			return ""
		}
		cur = strings.TrimSpace(rem)
	}
	return cur
}

func readQualifiedIdentifier(s string) ([]string, string, error) {
	cur := strings.TrimSpace(s)
	var parts []string
	for {
		if cur == "" {
			break
		}
		var part string
		if cur[0] == '"' {
			tok, rem, err := readToken(cur)
			if err != nil {
				return nil, cur, err
			}
			part = tok
			cur = strings.TrimSpace(rem)
		} else {
			i := 0
			for i < len(cur) {
				c := cur[i]
				if isSpace(c) || c == '.' || c == '(' || c == ')' || c == ';' || c == ',' {
					break
				}
				i++
			}
			if i == 0 {
				break
			}
			part = cur[:i]
			cur = strings.TrimSpace(cur[i:])
		}
		parts = append(parts, part)
		if strings.HasPrefix(cur, ".") {
			cur = strings.TrimSpace(cur[1:])
			continue
		}
		break
	}
	return parts, cur, nil
}

func splitWithStatement(sql string) (string, []string, error) {
	upper := strings.ToUpper(sql)
	if !strings.HasPrefix(upper, "WITH") {
		return "", nil, fmt.Errorf("not a WITH statement")
	}

	pos := len("WITH")
	// Skip optional RECURSIVE keyword (unless it's actually a CTE named "recursive" followed by AS or '(').
	pos = skipSpaces(sql, pos)
	if kw, next := readSQLWordAt(sql, pos); strings.EqualFold(kw, "RECURSIVE") {
		afterRec := skipSpaces(sql, next)
		if nextKw, _ := readSQLWordAt(sql, afterRec); !strings.EqualFold(nextKw, "AS") && (afterRec >= len(sql) || sql[afterRec] != '(') {
			pos = afterRec
		}
	}

	var ctes []string
	for {
		// Skip spaces
		for pos < len(sql) && isSpace(sql[pos]) {
			pos++
		}
		if pos >= len(sql) {
			return "", nil, fmt.Errorf("unexpected end of WITH statement")
		}

		// Skip CTE name and optional column list
		newPos, err := skipIdentifier(sql, pos)
		if err != nil {
			return "", nil, err
		}
		pos = newPos

		// Optional column list (col1, col2, ...)
		for pos < len(sql) && isSpace(sql[pos]) {
			pos++
		}
		if pos < len(sql) && sql[pos] == '(' {
			endParen, err := findClosingParen(sql, pos)
			if err != nil {
				return "", nil, err
			}
			pos = endParen + 1
		}

		// Expect AS [NOT] MATERIALIZED (
		for pos < len(sql) && isSpace(sql[pos]) {
			pos++
		}
		if !strings.HasPrefix(strings.ToUpper(sql[pos:]), "AS") {
			return "", nil, fmt.Errorf("missing AS in WITH clause")
		}
		pos += 2

		pos = skipSpaces(sql, pos)
		if kw, next := readSQLWordAt(sql, pos); strings.EqualFold(kw, "NOT") {
			afterNot := skipSpaces(sql, next)
			if kw2, next2 := readSQLWordAt(sql, afterNot); strings.EqualFold(kw2, "MATERIALIZED") {
				pos = skipSpaces(sql, next2)
			}
		} else if strings.EqualFold(kw, "MATERIALIZED") {
			pos = skipSpaces(sql, next)
		}

		// Expect (
		if pos >= len(sql) || sql[pos] != '(' {
			return "", nil, fmt.Errorf("missing ( after AS in WITH clause")
		}

		// Find matching )
		endParen, err := findClosingParen(sql, pos)
		if err != nil {
			return "", nil, err
		}

		ctes = append(ctes, sql[pos+1:endParen])
		pos = endParen + 1

		// Check for comma or main query
		for pos < len(sql) && isSpace(sql[pos]) {
			pos++
		}
		if pos >= len(sql) {
			return "", nil, fmt.Errorf("unexpected end after CTE")
		}
		if sql[pos] == ',' {
			pos++
			continue
		} else {
			// The rest is the main query
			return sql[pos:], ctes, nil
		}
	}
}

func splitParenthesized(sql string) (inner string, remaining string, err error) {
	sql = strings.TrimSpace(sql)
	if !strings.HasPrefix(sql, "(") {
		return "", "", fmt.Errorf("not a parenthesized statement")
	}
	endParen, err := findClosingParen(sql, 0)
	if err != nil {
		return "", "", err
	}
	return sql[1:endParen], sql[endParen+1:], nil
}

func findClosingParen(sql string, startPos int) (int, error) {
	depth := 0
	for i := startPos; i < len(sql); i++ {
		c := sql[i]
		if kind, end, _ := util.SQLQuotedSpan(sql, i); kind != util.SQLQuoteNone {
			i = end - 1
			continue
		}
		if end := util.SQLBlockCommentEnd(sql, i); end != i {
			i = end - 1
			continue
		}
		if end := util.SQLLineCommentEnd(sql, i); end != i {
			i = end - 1
			continue
		}
		if c == '(' {
			depth++
		} else if c == ')' {
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return -1, fmt.Errorf("unmatched parenthesis")
}

func skipIdentifier(sql string, pos int) (int, error) {
	if pos >= len(sql) {
		return pos, nil
	}
	if sql[pos] == '"' {
		// Quoted identifier
		for i := pos + 1; i < len(sql); i++ {
			if sql[i] == '"' {
				if i+1 < len(sql) && sql[i+1] == '"' {
					i++ // Escaped quote
					continue
				}
				return i + 1, nil
			}
		}
		return -1, fmt.Errorf("unclosed double quote")
	}
	// Unquoted identifier
	for i := pos; i < len(sql); i++ {
		c := sql[i]
		if isSpace(c) || c == '(' || c == ')' || c == ',' || c == ';' || c == '.' {
			return i, nil
		}
	}
	return len(sql), nil
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\n' || c == '\t' || c == '\r' || c == '\f' || c == '\v'
}
