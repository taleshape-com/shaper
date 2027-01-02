// SPDX-License-Identifier: MPL-2.0

package core

import (
	"errors"
	"fmt"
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
	return isTransactionControlStatementDepth(sqlString, 0)
}

func isTransactionControlStatementDepth(sqlString string, depth int) bool {
	if depth > 64 {
		// Fail closed on pathologically nested statements.
		return true
	}
	cur := strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sqlString))
	for cur != "" {
		// Unwrap EXPLAIN [ANALYZE] <stmt>: DuckDB actually executes COMMIT/ROLLBACK
		// inside EXPLAIN ANALYZE.
		if matchesPrefix(cur, []string{"EXPLAIN"}) {
			cur = strings.TrimSpace(cur[len("EXPLAIN"):])
			if strings.HasPrefix(cur, "(") {
				if _, afterParens, err := splitParenthesized(cur); err == nil {
					cur = strings.TrimSpace(afterParens)
				}
			} else if matchesPrefix(cur, []string{"ANALYZE"}) {
				cur = strings.TrimSpace(cur[len("ANALYZE"):])
			}
			continue
		}

		// Unwrap parenthesized statements like (COMMIT) or (SELECT 1) UNION (COMMIT)
		if strings.HasPrefix(cur, "(") {
			if unwrapped, ok := unwrapLeadingParens(cur, true); ok {
				cur = strings.TrimSpace(unwrapped)
				continue
			}
			inner, remaining, err := splitParenthesized(cur)
			if err != nil {
				return false
			}
			if isTransactionControlStatementDepth(inner, depth+1) {
				return true
			}
			remaining = strings.TrimSpace(remaining)
			if remaining == "" {
				return false
			}
			matchedOp := false
			for _, op := range []string{"UNION", "INTERSECT", "EXCEPT"} {
				if matchesPrefix(remaining, []string{op}) {
					rest := strings.TrimSpace(remaining[len(op):])
					if matchesPrefix(rest, []string{"ALL"}) {
						rest = strings.TrimSpace(rest[len("ALL"):])
					} else if matchesPrefix(rest, []string{"DISTINCT"}) {
						rest = strings.TrimSpace(rest[len("DISTINCT"):])
					}
					cur = rest
					matchedOp = true
					break
				}
			}
			if matchedOp {
				continue
			}
			return false
		}

		// Unwrap WITH ... <main>
		if matchesPrefix(cur, []string{"WITH"}) {
			remaining, ctes, err := splitWithStatement(cur)
			if err != nil {
				return false
			}
			for _, cte := range ctes {
				if isTransactionControlStatementDepth(cte, depth+1) {
					return true
				}
			}
			cur = strings.TrimSpace(remaining)
			continue
		}

		for _, stmt := range transactionControlStatements {
			if matchesPrefix(cur, stmt) {
				return true
			}
		}
		return false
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
	if app != nil && app.DuckDBDSN == ":memory:" && matchesPrefix(upper, []string{"ATTACH"}) {
		return true
	}
	for _, stmt := range sideEffectSQLStatements {
		if matchesPrefix(upper, stmt) {
			return true
		}
	}
	return false
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func matchesPrefix(sql string, prefix []string) bool {
	sub := sql
	for _, s := range prefix {
		if !hasPrefixFold(sub, s) {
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
	if app == nil || !app.NoPgSessionVars {
		for _, fn := range pgSessionVarsDisallowedFunctions {
			if app.IsSQLFunctionAllowed(fn) {
				continue
			}
			if name == fn {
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
	if app == nil || !app.NoPgSessionVars {
		for _, fn := range pgSessionVarsDisallowedFunctions {
			if app.IsSQLFunctionAllowed(fn) {
				continue
			}
			if matchesFunctionCall(lower, fn) {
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
	cur := strings.TrimSpace(sql)
	for {
		if cur == "" {
			return nil
		}

		// Handle WITH
		if matchesPrefix(cur, []string{"WITH"}) {
			remaining, ctes, err := splitWithStatement(cur)
			if err != nil {
				return fmt.Errorf("statement is not allowed in dashboards")
			}
			for _, cte := range ctes {
				if err := validateAllowedStatementStructure(app, cte); err != nil {
					return err
				}
			}
			cur = strings.TrimSpace(remaining)
			continue
		}

		// Handle parenthesized queries like (SELECT 1) or (SELECT 1) UNION ALL (SELECT 2)
		if strings.HasPrefix(cur, "(") {
			inner, remaining, err := splitParenthesized(cur)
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
			matchedOp := false
			for _, op := range []string{"UNION", "INTERSECT", "EXCEPT"} {
				if matchesPrefix(remaining, []string{op}) {
					rest := strings.TrimSpace(remaining[len(op):])
					if matchesPrefix(rest, []string{"ALL"}) {
						rest = strings.TrimSpace(rest[len("ALL"):])
					} else if matchesPrefix(rest, []string{"DISTINCT"}) {
						rest = strings.TrimSpace(rest[len("DISTINCT"):])
					}
					cur = rest
					matchedOp = true
					break
				}
			}
			if matchedOp {
				continue
			}
			// Also handle ORDER BY, LIMIT etc which can follow a parenthesized query
			if matchesPrefix(remaining, []string{"ORDER"}) ||
				matchesPrefix(remaining, []string{"LIMIT"}) ||
				matchesPrefix(remaining, []string{"OFFSET"}) ||
				matchesPrefix(remaining, []string{"FETCH"}) {
				return nil // These are reading-only modifiers
			}
			return fmt.Errorf("statement is not allowed in dashboards")
		}

		// Check against side effects
		if isSideEffect(app, cur) {
			if (app == nil || !app.NoPgSessionVars) && isPostgresAttachStatement(cur) {
				return fmt.Errorf("attaching PostgreSQL databases inside dashboards is not allowed while PostgreSQL session variables are enabled (attach PostgreSQL in init-sql or an init task, or pass --no-pg-session-vars)")
			}
			return nil
		}

		// Check against allowed reading statements
		matchedExplain := false
		for _, stmt := range allowedDataReadingStatements {
			if matchesPrefix(cur, stmt) {
				if stmt[0] == "EXPLAIN" {
					rest := strings.TrimSpace(cur[len("EXPLAIN"):])
					if rest == "" {
						return nil
					}
					if matchesPrefix(rest, []string{"ANALYZE"}) {
						rest = strings.TrimSpace(rest[len("ANALYZE"):])
					}
					if rest == "" {
						return nil
					}
					cur = rest
					matchedExplain = true
					break
				}
				return nil
			}
		}
		if matchedExplain {
			continue
		}

		return fmt.Errorf("statement is not allowed in dashboards")
	}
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

func readToken(s string) (token string, remaining string, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", nil
	}

	if s[0] == '\'' || s[0] == '"' {
		quote := s[0]
		var sb strings.Builder
		i := 1
		for i < len(s) {
			if s[i] == quote {
				if i+1 < len(s) && s[i+1] == quote {
					sb.WriteByte(quote)
					i += 2
					continue
				}
				return sb.String(), s[i+1:], nil
			}
			sb.WriteByte(s[i])
			i++
		}
		return "", "", fmt.Errorf("unclosed quote")
	}

	for i := 0; i < len(s); i++ {
		c := s[i]
		if isSpace(c) || c == ';' || c == '(' || c == ')' {
			return s[:i], s[i:], nil
		}
	}
	return s, "", nil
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

func splitWithStatement(sql string) (string, []string, error) {
	if !matchesPrefix(sql, []string{"WITH"}) {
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
		asWord, afterAs := readSQLWordAt(sql, pos)
		if !strings.EqualFold(asWord, "AS") {
			return "", nil, fmt.Errorf("missing AS in WITH clause")
		}
		pos = afterAs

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

// unwrapLeadingParens unwraps consecutive leading `(` groups in a single O(n) pass.
// When requireFullWrap is true, every leading `(` must close at the very end of sql
// (rejecting trailing set operations like `(SELECT ...) UNION (SELECT ...)`).
func unwrapLeadingParens(sql string, requireFullWrap bool) (string, bool) {
	var openPos []int
	pos := 0
	for pos < len(sql) {
		pos = skipSpaces(sql, pos)
		if pos < len(sql) && sql[pos] == '(' {
			openPos = append(openPos, pos)
			pos++
		} else {
			break
		}
	}
	k := len(openPos)
	if k == 0 {
		return sql, true
	}

	closePos := make([]int, k)
	for idx := range closePos {
		closePos[idx] = -1
	}

	depth := k
	for i := openPos[k-1] + 1; i < len(sql); i++ {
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
		switch sql[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return "", false
			}
			if depth < k && closePos[depth] == -1 {
				closePos[depth] = i
				if depth == 0 && !requireFullWrap {
					return strings.TrimSpace(sql[openPos[k-1]+1 : closePos[k-1]]), true
				}
			}
		}
	}
	if depth != 0 {
		return "", false
	}
	for idx := 0; idx < k; idx++ {
		if closePos[idx] < 0 {
			return "", false
		}
		if requireFullWrap {
			limit := len(sql)
			if idx > 0 {
				limit = closePos[idx-1]
			}
			if skipSpaces(sql, closePos[idx]+1) != limit {
				return "", false
			}
		}
	}
	return strings.TrimSpace(sql[openPos[k-1]+1 : closePos[k-1]]), true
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
