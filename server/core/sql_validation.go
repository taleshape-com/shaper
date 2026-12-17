// SPDX-License-Identifier: MPL-2.0

package core

import (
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
	trimmed := strings.TrimSpace(sqlString)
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
	trimmed := strings.TrimSpace(sqlString)
	if !matchesPrefix(strings.ToUpper(trimmed), []string{"ATTACH"}) {
		return false
	}
	return pgAttachTypeRegex.MatchString(trimmed) || pgAttachSchemeRegex.MatchString(trimmed)
}

// Some SQL statements are only used for their side effects and should not be shown on the dashboard.
// We ignore case and extra whitespace when matching the statements
func isSideEffect(app *App, sqlString string) bool {
	upper := strings.ToUpper(strings.TrimSpace(sqlString))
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
// mutation (set_config), or intentional error raising (which could exfiltrate
// data through error output).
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
// (single-quoted, E-strings, and dollar-quoted $tag$...$tag$) and SQL comments
// (-- line comments and nested /* */ block comments) with spaces so
// function-name checks do not false-positive on text inside strings or comments
// and cannot be desynchronized by quotes inside dollar-quoted strings or
// double-quoted identifiers.
func stripStringsAndComments(sql string) string {
	var sb strings.Builder
	sb.Grow(len(sql))
	for i := 0; i < len(sql); i++ {
		c := sql[i]

		// Line comment: replace through end of line
		if c == '-' && i+1 < len(sql) && sql[i+1] == '-' {
			sb.WriteString("  ")
			i += 2
			for i < len(sql) && sql[i] != '\n' {
				sb.WriteByte(' ')
				i++
			}
			if i < len(sql) {
				sb.WriteByte('\n')
			}
			continue
		}

		// Block comment: replace through closing */
		if c == '/' && i+1 < len(sql) && sql[i+1] == '*' {
			sb.WriteString("  ")
			i += 2
			depth := 1
			for i < len(sql) && depth > 0 {
				if sql[i] == '/' && i+1 < len(sql) && sql[i+1] == '*' {
					depth++
					sb.WriteString("  ")
					i += 2
				} else if sql[i] == '*' && i+1 < len(sql) && sql[i+1] == '/' {
					depth--
					sb.WriteString("  ")
					i += 2
				} else {
					sb.WriteByte(' ')
					i++
				}
			}
			i--
			continue
		}

		// Double-quoted identifier: copy verbatim (preserving quoted function
		// names like "postgres_execute"() for detection) while preventing any
		// single quotes inside the identifier from starting a string literal.
		if c == '"' {
			sb.WriteByte('"')
			i++
			for i < len(sql) {
				if sql[i] == '"' {
					if i+1 < len(sql) && sql[i+1] == '"' {
						sb.WriteString(`""`)
						i += 2
						continue
					}
					sb.WriteByte('"')
					break
				}
				sb.WriteByte(sql[i])
				i++
			}
			continue
		}

		// Dollar-quoted string ($tag$...$tag$, including $$...$$): blank interior
		if c == '$' {
			if tag, ok := util.MatchDollarQuoteTag(sql, i); ok {
				sb.WriteString(tag)
				i += len(tag)
				for i < len(sql) {
					if strings.HasPrefix(sql[i:], tag) {
						sb.WriteString(tag)
						i += len(tag) - 1
						break
					}
					sb.WriteByte(' ')
					i++
				}
				continue
			}
		}

		// E-string with backslash escapes: E'...' (only when E is not part of a preceding identifier, e.g. CASE'...')
		if (c == 'E' || c == 'e') && i+1 < len(sql) && sql[i+1] == '\'' {
			prevIsIdent := false
			if i > 0 {
				prev := sql[i-1]
				prevIsIdent = (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '_'
			}
			if !prevIsIdent {
				sb.WriteByte(c)
				sb.WriteByte('\'')
				i += 2
				for i < len(sql) {
					if sql[i] == '\\' && i+1 < len(sql) {
						sb.WriteString("  ")
						i += 2
						continue
					}
					if sql[i] == '\'' {
						if i+1 < len(sql) && sql[i+1] == '\'' {
							sb.WriteString("  ")
							i += 2
							continue
						}
						sb.WriteByte('\'')
						break
					}
					sb.WriteByte(' ')
					i++
				}
				continue
			}
		}

		// Regular single-quoted string
		if c == '\'' {
			sb.WriteByte('\'')
			i++
			for i < len(sql) {
				if sql[i] == '\'' {
					if i+1 < len(sql) && sql[i+1] == '\'' {
						sb.WriteString("  ")
						i += 2
						continue
					}
					sb.WriteByte('\'')
					break
				}
				sb.WriteByte(' ')
				i++
			}
			continue
		}

		sb.WriteByte(c)
	}
	return sb.String()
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
		rest := strings.TrimLeft(lower[pos+len(fn):], " \t\r\n\f\v")
		if strings.HasPrefix(rest, "(") {
			return true
		}
		// Handle quoted identifiers: "postgres_query"(
		if strings.HasPrefix(rest, "\"") {
			rest2 := strings.TrimLeft(rest[1:], " \t\r\n\f\v")
			if strings.HasPrefix(rest2, "(") {
				return true
			}
		}
		idx = pos + len(fn)
	}
	return false
}

func checkDisallowedFunctions(app *App, sql string) error {
	lower := strings.ToLower(stripStringsAndComments(sql))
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
	return nil
}

func ValidateDashboardStatement(app *App, sql string) error {
	sql = strings.TrimSpace(sql)
	if sql == "" {
		return nil
	}
	if err := checkDisallowedFunctions(app, sql); err != nil {
		return err
	}
	return validateAllowedStatementStructure(app, sql)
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

func IsAllowedStatement(app *App, sql string) bool {
	return ValidateDashboardStatement(app, sql) == nil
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
			if err := ValidateTaskStatement(app, cte); err != nil {
				return err
			}
		}
		return ValidateTaskStatement(app, remaining)
	}

	// Handle parenthesized queries like (SELECT 1)
	if strings.HasPrefix(upper, "(") {
		inner, remaining, err := splitParenthesized(sql)
		if err != nil {
			return fmt.Errorf("invalid parenthesized statement: %w", err)
		}
		if err := ValidateTaskStatement(app, inner); err != nil {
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
				return ValidateTaskStatement(app, rest)
			}
		}
		// Also handle ORDER BY, LIMIT etc which can follow a parenthesized query
		if strings.HasPrefix(remUpper, "ORDER") || strings.HasPrefix(remUpper, "LIMIT") || strings.HasPrefix(remUpper, "OFFSET") || strings.HasPrefix(remUpper, "FETCH") {
			return nil
		}
		return fmt.Errorf("unexpected tokens after parenthesized statement")
	}

	// Block specific statements
	for _, stmt := range disallowedTaskStatements {
		if matchesPrefix(upper, stmt) {
			return fmt.Errorf("Statement not allowed in tasks (%s)", stmt[0])
		}
	}

	// Handle INSTALL/LOAD
	if strings.HasPrefix(upper, "INSTALL") || strings.HasPrefix(upper, "LOAD") || strings.HasPrefix(upper, "FORCE INSTALL") {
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
	upper := strings.ToUpper(sql)
	if !strings.HasPrefix(upper, "WITH") {
		return "", nil, fmt.Errorf("not a WITH statement")
	}

	pos := len("WITH")
	// Skip RECURSIVE
	restUpper := strings.TrimSpace(upper[pos:])
	if strings.HasPrefix(restUpper, "RECURSIVE") {
		pos += strings.Index(upper[pos:], "RECURSIVE") + len("RECURSIVE")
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

		// Expect AS
		for pos < len(sql) && isSpace(sql[pos]) {
			pos++
		}
		if !strings.HasPrefix(strings.ToUpper(sql[pos:]), "AS") {
			return "", nil, fmt.Errorf("missing AS in WITH clause")
		}
		pos += 2

		// Expect (
		for pos < len(sql) && isSpace(sql[pos]) {
			pos++
		}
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
	var inSingleQuote bool
	var inDoubleQuote bool
	depth := 0
	for i := startPos; i < len(sql); i++ {
		c := sql[i]
		// Skip line comments
		if c == '-' && !inSingleQuote && !inDoubleQuote && i+1 < len(sql) && sql[i+1] == '-' {
			i += 2
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			continue
		}
		// Skip dollar-quoted strings
		if c == '$' && !inSingleQuote && !inDoubleQuote {
			if tag, ok := util.MatchDollarQuoteTag(sql, i); ok {
				i += len(tag)
				for i < len(sql) {
					if strings.HasPrefix(sql[i:], tag) {
						i += len(tag) - 1
						break
					}
					i++
				}
				continue
			}
		}
		// Skip block comments
		if c == '/' && !inSingleQuote && !inDoubleQuote && i+1 < len(sql) && sql[i+1] == '*' {
			commentDepth := 1
			i += 2
			for i < len(sql) && commentDepth > 0 {
				if sql[i] == '/' && i+1 < len(sql) && sql[i+1] == '*' {
					commentDepth++
					i += 2
				} else if sql[i] == '*' && i+1 < len(sql) && sql[i+1] == '/' {
					commentDepth--
					i += 2
				} else {
					i++
				}
			}
			i--
			continue
		}
		if c == '\'' && !inDoubleQuote {
			if i+1 < len(sql) && sql[i+1] == '\'' {
				i++ // Escaped quote
				continue
			}
			inSingleQuote = !inSingleQuote
			continue
		}
		if c == '"' && !inSingleQuote {
			if i+1 < len(sql) && sql[i+1] == '"' {
				i++ // Escaped quote
				continue
			}
			inDoubleQuote = !inDoubleQuote
			continue
		}
		if inSingleQuote || inDoubleQuote {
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
