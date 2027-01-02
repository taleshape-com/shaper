// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"shaper/server/util"
	"strings"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
)

// ValidateOptions controls how ValidateDashboard executes and reports errors.
type ValidateOptions struct {
	// RedactDataErrors enforces two-phase validation with fail-closed redaction
	// of any runtime or data-dependent error messages (preventing cell values
	// from leaking to callers without data:query / dashboard:read permissions).
	RedactDataErrors bool
	// StaticOnly runs only Phase 1 (bind/plan) without executing data-reading queries.
	StaticOnly bool
}

// safeValidationError marks an error whose message has already been verified or
// sanitized for non-data-access callers.
type safeValidationError struct {
	msg string
}

func (e *safeValidationError) Error() string {
	return e.msg
}

var (
	pivotKeywordRegex       = regexp.MustCompile(`(?i)\bPIVOT\b`)
	conversionStringRegex   = regexp.MustCompile(`(?i)^(?:duckdb:\s*)?Conversion Error:\s*Could not convert string\s+'.*'\s+to\s+([A-Za-z0-9_()\[\], ]+?)(?:\s+when casting|\r?\n|$)`)
	conversionTypeRegex     = regexp.MustCompile(`(?i)^(?:duckdb:\s*)?Conversion Error:\s*Unimplemented type for cast\s*\(([^)\r\n]+)\)`)
	conversionTypeCastRegex = regexp.MustCompile(`(?i)^(?:duckdb:\s*)?Conversion Error:\s*Type\s+\S.*?\s+can't be cast (?:as|to)\s+`)
	conversionGeneralRegex  = regexp.MustCompile(`(?i)^(?:duckdb:\s*)?Conversion Error:\s*Failed to cast value.*\s+to\s+type\s+([A-Za-z0-9_()\[\], ]+?)(?:\r?\n|$)`)
	doubleQuotedIdentRegex  = regexp.MustCompile(`"([^"]+)"`)
	sqlWordTokenRegex       = regexp.MustCompile(`[A-Za-z0-9_]+`)
	candidateBindingsRegex  = regexp.MustCompile(`(?is)\n?\s*Candidate (?:bindings|Entries|tables):.*$`)
	didYouMeanRegex         = regexp.MustCompile(`(?is)\n?\s*Did you mean:?.*$`)
	catalogNameRegex        = regexp.MustCompile(`(?is)(\bwith name\s+)(.+)(\s+(?:does not exist|already exists|not found|is not|cannot be)(?:[!.]|\s|$))`)
	quotedCatalogObjRegex   = regexp.MustCompile(`(?is)(\b(?:Catalog|Schema|Table|Column|View|Function|Macro|Type|Sequence)\s+")(.+)("\s+(?:does not exist|already exists|not found|is not|cannot be))`)
	configParamRegex        = regexp.MustCompile(`(?is)(\bunrecognized configuration parameter\s+")(.+)("(?:\s|$))`)
	structTypeRegex         = regexp.MustCompile(`(?i)\b(?:STRUCT|ENUM)\s*\(`)
	decimalTypeRegex        = regexp.MustCompile(`^(?:DECIMAL|NUMERIC)\(\d{1,2}(?:,\s*\d{1,2})?\)$`)
	safeBaseDuckDBTypes     = map[string]bool{
		"BOOLEAN": true, "BOOL": true,
		"TINYINT": true, "INT1": true,
		"SMALLINT": true, "INT2": true, "SHORT": true,
		"INTEGER": true, "INT": true, "INT4": true, "INT32": true, "SIGNED": true,
		"BIGINT": true, "INT8": true, "INT64": true, "LONG": true,
		"HUGEINT": true, "INT128": true,
		"UTINYINT": true, "UINT8": true,
		"USMALLINT": true, "UINT16": true,
		"UINTEGER": true, "UINT32": true,
		"UBIGINT": true, "UINT64": true,
		"UHUGEINT": true, "UINT128": true,
		"FLOAT": true, "FLOAT4": true, "REAL": true,
		"DOUBLE": true, "FLOAT8": true,
		"VARCHAR": true, "TEXT": true, "STRING": true, "CHAR": true, "BPCHAR": true,
		"BLOB": true, "BYTEA": true, "BINARY": true, "VARBINARY": true,
		"BIT": true, "BITSTRING": true,
		"DATE": true, "TIME": true, "TIMETZ": true, "TIME WITH TIME ZONE": true,
		"TIMESTAMP": true, "DATETIME": true, "TIMESTAMP_S": true, "TIMESTAMP_MS": true, "TIMESTAMP_NS": true,
		"TIMESTAMPTZ": true, "TIMESTAMP WITH TIME ZONE": true,
		"INTERVAL": true, "UUID": true, "JSON": true, "SQLNULL": true,
	}
)

// dynamicCatalogLookupFunctions lists DuckDB functions that resolve a runtime
// string argument as a catalog, configuration, or struct-key identifier. Errors
// from queries calling these must redact identifiers unconditionally so callers
// cannot use SQL aliases as a dictionary/character oracle.
var dynamicCatalogLookupFunctions = []string{
	"query_table",
	"current_setting",
	"pragma_table_info",
	"pragma_storage_info",
	"pragma_metadata_info",
	"struct_extract",
}

func hasStructTypeName(s string) bool {
	return structTypeRegex.MatchString(s)
}

func usesDynamicCatalogLookup(sqlString string) bool {
	lower := strings.ToLower(stripStringsAndComments(util.NormalizeSQLUnicodeSpaces(sqlString)))
	for _, fn := range dynamicCatalogLookupFunctions {
		if matchesFunctionCall(lower, fn) {
			return true
		}
	}
	return false
}

// ValidateDashboard validates a Shaper dashboard SQL document. When
// opts.RedactDataErrors is true, each query is validated in two phases:
//   - Phase 1 (PREPARE): catches pre-execution syntax, catalog, and binder errors
//     before reading row data, with dynamic PIVOT safeguards.
//   - Phase 2 (Execute): runs against live DuckDB/extensions/files to catch
//     data-dependent errors, passing any failure through a fail-closed sanitizer
//     so actual cell values can never appear in the returned error message.
func ValidateDashboard(app *App, ctx context.Context, content string, opts ValidateOptions) error {
	if app.NoCustomSQL {
		return fmt.Errorf("custom SQL is disabled")
	}
	if !opts.RedactDataErrors && !opts.StaticOnly {
		_, err := QueryDashboard(app, ctx, DashboardQuery{
			Content: content,
			ID:      "validate",
		}, nil, nil)
		return err
	}

	taintedByPivot := false
	// A dynamic catalog lookup can be wrapped in a temp macro or view and then
	// called from a later query whose text no longer names the lookup
	// function. Once any query in the document uses one, treat every later
	// query as a dynamic lookup too.
	taintedByDynamicLookup := false

	makeRunner := func(conn *sqlx.Conn) func(queryIndex int, sqlString string, singleVars map[string]string, multiVars map[string][]string) (Rows, []*sql.ColumnType, error) {
		return func(queryIndex int, sqlString string, singleVars map[string]string, multiVars map[string][]string) (Rows, []*sql.ColumnType, error) {
			queryNum := queryIndex + 1
			usesPivot := containsPivotKeyword(sqlString)
			if usesPivot && isCreateTempRelation(sqlString) {
				taintedByPivot = true
			}
			pivotSensitive := usesPivot || taintedByPivot
			if usesDynamicCatalogLookup(sqlString) {
				taintedByDynamicLookup = true
			}
			dynamicLookup := taintedByDynamicLookup

			queryCtx, cancel := withQueryTimeout(ctx, app.queryTimeout())
			defer cancel()

			varPrefix, varCleanup := buildVarPrefixNoSearchPath(app, singleVars, multiVars)
			if varPrefix != "" {
				if _, err := conn.ExecContext(queryCtx, varPrefix); err != nil {
					err = wrapQueryTimeoutErr(queryCtx, ctx, err)
					if !opts.RedactDataErrors {
						return nil, nil, fmt.Errorf("Error setting vars in query %d: %w", queryIndex, err)
					}
					return nil, nil, &safeValidationError{
						msg: fmt.Sprintf("Error in query %d: failed to initialize query variables (details redacted)", queryNum),
					}
				}
			}

			cleanupVars := func() error {
				if varCleanup == "" {
					return nil
				}
				cCtx, cCancel := cleanupContext(ctx)
				defer cCancel()
				_, err := conn.ExecContext(cCtx, varCleanup)
				return err
			}

			// Phase 1: Bind/plan via PrepareContext before scanning rows.
			// Note: DuckDB cannot duckdb_prepare certain DDL/session statements
			// (e.g. USE, CREATE TEMP MACRO) or CTAS containing dynamic PIVOT.
			if !isNonPreparableSideEffect(sqlString) && !(isCreateTempRelation(sqlString) && usesPivot) {
				stmt, prepErr := conn.PrepareContext(queryCtx, sqlString+";")
				if prepErr != nil {
					prepErr = wrapQueryTimeoutErr(queryCtx, ctx, prepErr)
					_ = cleanupVars()
					if !opts.RedactDataErrors {
						return nil, nil, fmt.Errorf("Error querying DB in query %d: %w", queryIndex, prepErr)
					}
					if errors.Is(prepErr, ErrQueryTimeout) {
						return nil, nil, &safeValidationError{msg: sanitizeRuntimeError(queryNum, prepErr)}
					}
					return nil, nil, &safeValidationError{
						msg: formatPhase1Error(queryNum, prepErr, sqlString, pivotSensitive, dynamicLookup),
					}
				}
				_ = stmt.Close()
			}

			if opts.StaticOnly && !isSideEffect(app, sqlString) {
				if cleanupErr := cleanupVars(); cleanupErr != nil {
					if !opts.RedactDataErrors {
						return nil, nil, fmt.Errorf("Error cleaning up vars in query %d: %v", queryIndex, cleanupErr)
					}
					return nil, nil, &safeValidationError{
						msg: fmt.Sprintf("Error in query %d: failed cleaning up query variables", queryNum),
					}
				}
				return Rows{}, nil, nil
			}

			// Phase 2: Execute against live DuckDB/extensions/files to catch runtime errors.
			execSQL, isBudgetExceeded, budgetCleanup := prepareBoundedSelectQuery(app.hasBudgetUDF(queryCtx), sqlString, app.queryMaxRows(), inEngineRenderBudget(app.queryMaxBytes()))
			defer budgetCleanup()

			rows, execErr := conn.QueryxContext(queryCtx, execSQL+";")
			if execErr != nil {
				if isBudgetExceeded() || isBudgetExceededErr(execErr) {
					execErr = fmt.Errorf("%w (%d bytes) in query %d", ErrQueryResultTooLarge, app.queryMaxBytes(), queryNum)
				} else {
					execErr = wrapQueryTimeoutErr(queryCtx, ctx, execErr)
				}
			}
			if cleanupErr := cleanupVars(); cleanupErr != nil {
				if rows != nil {
					_ = rows.Close()
				}
				if !opts.RedactDataErrors {
					return nil, nil, fmt.Errorf("Error cleaning up vars in query %d: %v", queryIndex, cleanupErr)
				}
				return nil, nil, &safeValidationError{
					msg: fmt.Sprintf("Error in query %d: failed cleaning up query variables", queryNum),
				}
			}
			if execErr != nil {
				if !opts.RedactDataErrors {
					return nil, nil, fmt.Errorf("Error querying DB in query %d: %w", queryIndex, execErr)
				}
				// A failure during execution may embed data-derived identifiers or
				// values even when the statement could not be prepared in Phase 1,
				// so route all execution errors through the fail-closed sanitizer.
				return nil, nil, &safeValidationError{msg: sanitizeRuntimeError(queryNum, execErr)}
			}
			defer rows.Close()

			queryRows, colTypes, scanErr := app.scanDashboardRows(queryCtx, rows, queryIndex, "validate")
			if scanErr != nil {
				if isBudgetExceeded() || isBudgetExceededErr(scanErr) {
					scanErr = fmt.Errorf("%w (%d bytes) in query %d", ErrQueryResultTooLarge, app.queryMaxBytes(), queryNum)
				} else {
					scanErr = wrapQueryTimeoutErr(queryCtx, ctx, scanErr)
				}
				if !opts.RedactDataErrors {
					return nil, nil, scanErr
				}
				return nil, nil, &safeValidationError{
					msg: sanitizeRuntimeError(queryNum, scanErr),
				}
			}
			return queryRows, colTypes, nil
		}
	}

	_, err := queryDashboardWithOptions(app, ctx, DashboardQuery{
		Content: content,
		ID:      "validate",
	}, nil, nil, makeRunner)
	if err == nil {
		return nil
	}

	var safeErr *safeValidationError
	if errors.As(err, &safeErr) {
		return errors.New(safeErr.msg)
	}
	if !opts.RedactDataErrors {
		return err
	}
	return sanitizePostQueryError(err)
}

func containsPivotKeyword(sqlString string) bool {
	stripped := stripStringsAndComments(util.NormalizeSQLUnicodeSpaces(sqlString))
	stripped = stripDoubleQuotedIdentifiers(stripped)
	return pivotKeywordRegex.MatchString(stripped)
}

func stripDoubleQuotedIdentifiers(sql string) string {
	var sb strings.Builder
	sb.Grow(len(sql))
	inDoubleQuote := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if c == '"' {
			if inDoubleQuote && i+1 < len(sql) && sql[i+1] == '"' {
				sb.WriteString("  ")
				i++
				continue
			}
			inDoubleQuote = !inDoubleQuote
			sb.WriteByte('"')
			continue
		}
		if inDoubleQuote {
			sb.WriteByte(' ')
		} else {
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

func isCreateTempRelation(sqlString string) bool {
	upper := strings.ToUpper(strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sqlString)))
	prefixes := [][]string{
		{"CREATE", "TEMPORARY", "TABLE"},
		{"CREATE", "TEMPORARY", "VIEW"},
		{"CREATE", "TEMP", "TABLE"},
		{"CREATE", "TEMP", "VIEW"},
		{"CREATE", "OR", "REPLACE", "TEMPORARY", "TABLE"},
		{"CREATE", "OR", "REPLACE", "TEMPORARY", "VIEW"},
		{"CREATE", "OR", "REPLACE", "TEMP", "TABLE"},
		{"CREATE", "OR", "REPLACE", "TEMP", "VIEW"},
	}
	for _, p := range prefixes {
		if matchesPrefix(upper, p) {
			return true
		}
	}
	return false
}

// isNonPreparableSideEffect returns true for session/DDL side-effect statements
// that DuckDB does not support via duckdb_prepare or that cannot read rows.
func isNonPreparableSideEffect(sqlString string) bool {
	upper := strings.ToUpper(strings.TrimSpace(util.NormalizeSQLUnicodeSpaces(sqlString)))
	prefixes := [][]string{
		{"USE"},
		{"BEGIN"},
		{"COMMIT"},
		{"ROLLBACK"},
		{"ABORT"},
		{"CALL"},
		{"RESET", "VARIABLE"},
		{"ATTACH"},
		{"CREATE", "TEMP", "MACRO"},
		{"CREATE", "TEMP", "FUNCTION"},
		{"CREATE", "TEMPORARY", "MACRO"},
		{"CREATE", "TEMPORARY", "FUNCTION"},
		{"CREATE", "OR", "REPLACE", "TEMP", "MACRO"},
		{"CREATE", "OR", "REPLACE", "TEMP", "FUNCTION"},
		{"CREATE", "OR", "REPLACE", "TEMPORARY", "MACRO"},
		{"CREATE", "OR", "REPLACE", "TEMPORARY", "FUNCTION"},
	}
	for _, p := range prefixes {
		if matchesPrefix(upper, p) {
			return true
		}
	}
	return false
}

func formatPhase1Error(queryNum int, err error, sqlString string, pivotSensitive, dynamicLookup bool) string {
	msg := strings.TrimSpace(err.Error())

	// True SQL syntax errors are already caught before Phase 1 by
	// checkDashboardStatement using the isolated, data-free DuckDB parser.
	// A Parser/Syntax Error during Phase 1 PrepareContext comes from DuckDB
	// parsing a dynamically evaluated argument (e.g. QualifiedName::Parse on a
	// variable in query_table or pragma_table_info) and can echo raw values, so
	// fail closed.
	if isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeParser, duckdb.ErrorTypeSyntax}, "Parser Error:", "Syntax Error:") {
		return fmt.Sprintf("Error in query %d: Parser Error: failed to parse dynamic input (details redacted)", queryNum)
	}

	// Safe compile-time catalog/binder/unsupported-feature errors.
	if isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeCatalog, duckdb.ErrorTypeBinder, duckdb.ErrorTypeNotImplemented}, "Catalog Error:", "Binder Error:", "Not implemented Error:") {
		return sanitizeBindError(queryNum, msg, sqlString, pivotSensitive, dynamicLookup)
	}

	// Safe compile-time type-level conversion errors (e.g. casting an incompatible
	// type to a Shaper UNION type like RELOAD, DATEPICKER, or LINECHART). These
	// contain only SQL type names and no row values, except when a STRUCT type
	// could embed data-derived field names (from PIVOT, read_json_auto, etc.).
	if isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeConversion}, "Conversion Error:") && conversionTypeCastRegex.MatchString(msg) {
		if pivotSensitive {
			return fmt.Sprintf("Error in query %d: Conversion Error: incompatible type for cast (details redacted for PIVOT query)", queryNum)
		}
		if hasStructTypeName(msg) {
			return fmt.Sprintf("Error in query %d: Conversion Error: incompatible type for cast (STRUCT type details redacted)", queryNum)
		}
		return fmt.Sprintf("Error in query %d: %s", queryNum, msg)
	}

	// Any other error during Phase 1 (e.g. CSV sniffing Invalid Input Error or
	// IO Error reading external files) goes through the fail-closed sanitizer.
	return sanitizeRuntimeError(queryNum, err)
}

// isDuckDBError classifies err by the typed duckdb.Error.Type when available,
// falling back to strict leading-prefix matching (never substring matching) so
// an Invalid Input Error wrapping a user-supplied string cannot masquerade as
// another error category such as Conversion Error.
func isDuckDBError(err error, msg string, types []duckdb.ErrorType, prefixes ...string) bool {
	var duckErr *duckdb.Error
	if errors.As(err, &duckErr) {
		for _, t := range types {
			if duckErr.Type == t {
				return true
			}
		}
		return false
	}
	return hasDuckDBErrorPrefix(msg, prefixes...)
}

func hasDuckDBErrorPrefix(msg string, prefixes ...string) bool {
	trimmed := strings.TrimSpace(msg)
	for {
		switch {
		case strings.HasPrefix(trimmed, "duckdb: "):
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "duckdb: "))
		case strings.HasPrefix(trimmed, "database/sql: "):
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "database/sql: "))
		default:
			goto done
		}
	}
done:
	for _, p := range prefixes {
		if strings.HasPrefix(trimmed, p) {
			return true
		}
	}
	return false
}

// isSafeTargetTypeName strictly allowlists built-in DuckDB SQL type names
// (plus optional [] array suffixes and DECIMAL(p,s)) so attacker-controlled
// substrings embedded inside a failed string value can never be echoed as a
// target type name.
func isSafeTargetTypeName(target string) bool {
	if target == "" || len(target) > 64 || hasStructTypeName(target) {
		return false
	}
	upper := strings.ToUpper(strings.TrimSpace(target))
	for strings.HasSuffix(upper, "[]") {
		upper = strings.TrimSpace(strings.TrimSuffix(upper, "[]"))
	}
	if safeBaseDuckDBTypes[upper] {
		return true
	}
	return decimalTypeRegex.MatchString(upper)
}

func isSafeCastPair(pair string) bool {
	// DuckDB formats unimplemented cast pairs as "<src> -> <dst>"
	parts := strings.Split(pair, "->")
	if len(parts) != 2 {
		return false
	}
	return isSafeTargetTypeName(strings.TrimSpace(parts[0])) && isSafeTargetTypeName(strings.TrimSpace(parts[1]))
}

func extractSQLTokens(sqlString string) map[string]bool {
	tokens := make(map[string]bool)
	for _, m := range doubleQuotedIdentRegex.FindAllStringSubmatch(sqlString, -1) {
		if len(m) > 1 && m[1] != "" {
			tokens[strings.ToLower(m[1])] = true
		}
	}
	stripped := stripStringsAndComments(sqlString)
	for _, tok := range sqlWordTokenRegex.FindAllString(stripped, -1) {
		tokens[strings.ToLower(tok)] = true
	}
	return tokens
}

// sanitizeBindError redacts identifiers in a Binder/Catalog error. dynamicLookup
// must be true when this query, or an earlier query in the same document (which
// may have wrapped the lookup in a macro or view), calls a dynamic catalog
// lookup function.
func sanitizeBindError(queryNum int, msg string, sqlString string, pivotSensitive, dynamicLookup bool) string {
	dynamicLookup = dynamicLookup || usesDynamicCatalogLookup(sqlString) || strings.Contains(msg, "Could not find key")

	// Strip candidate lists and suggestions on PIVOT-tainted queries (which can
	// enumerate data-derived column names) and on dynamic catalog/key lookups
	// (where suggestions or candidate lists act as an existence/edit-distance oracle).
	cleaned := msg
	if pivotSensitive || dynamicLookup {
		cleaned = candidateBindingsRegex.ReplaceAllString(cleaned, "")
		cleaned = didYouMeanRegex.ReplaceAllString(cleaned, "")
		cleaned = strings.TrimSpace(cleaned)
	}

	// Redact identifiers in Binder/Catalog errors that are not tokens from the
	// submitted SQL: those names can be built from SQL variables or files
	// (e.g. query_table, current_setting, pragma_table_info, pragma_metadata_info).
	// For dynamic catalog/key lookups, redact unconditionally (nil sqlTokens) so
	// callers cannot smuggle candidate words/characters as SQL aliases to build
	// a character-by-character exfiltration oracle.
	var sqlTokens map[string]bool
	if !dynamicLookup {
		sqlTokens = extractSQLTokens(sqlString)
	}
	cleaned = redactDynamicNameMatches(cleaned, catalogNameRegex, sqlTokens, false)
	cleaned = redactDynamicNameMatches(cleaned, quotedCatalogObjRegex, sqlTokens, true)
	cleaned = redactDynamicNameMatches(cleaned, configParamRegex, sqlTokens, true)
	cleaned = doubleQuotedIdentRegex.ReplaceAllStringFunc(cleaned, func(match string) string {
		inner := match[1 : len(match)-1]
		if inner != "" && sqlTokens[strings.ToLower(inner)] {
			return match
		}
		return `"<redacted>"`
	})

	if pivotSensitive {
		return fmt.Sprintf("Error in query %d: %s (candidate bindings redacted for PIVOT query)", queryNum, cleaned)
	}
	return fmt.Sprintf("Error in query %d: %s", queryNum, cleaned)
}

func redactDynamicNameMatches(msg string, re *regexp.Regexp, sqlTokens map[string]bool, innerQuoted bool) string {
	matches := re.FindAllStringSubmatchIndex(msg, -1)
	if len(matches) == 0 {
		return msg
	}
	var sb strings.Builder
	last := 0
	for _, m := range matches {
		sb.WriteString(msg[last:m[4]])
		raw := msg[m[4]:m[5]]
		name := strings.TrimSpace(raw)
		if !innerQuoted && len(name) >= 2 && strings.HasPrefix(name, `"`) && strings.HasSuffix(name, `"`) {
			name = name[1 : len(name)-1]
		}
		if name != "" && sqlTokens[strings.ToLower(name)] {
			sb.WriteString(raw)
		} else {
			sb.WriteString("<redacted>")
		}
		last = m[5]
	}
	sb.WriteString(msg[last:])
	return sb.String()
}

// sanitizeRuntimeError is strictly allowlist-based and fail-closed: it preserves
// the DuckDB error category and safe structural details (like target cast type)
// while never echoing cell values or raw runtime payloads.
func sanitizeRuntimeError(queryNum int, err error) string {
	msg := strings.TrimSpace(err.Error())

	switch {
	case errors.Is(err, ErrQueryTimeout):
		return fmt.Sprintf("Error in query %d: Query execution timed out", queryNum)

	case errors.Is(err, ErrQueryResultTooLarge):
		return fmt.Sprintf("Error in query %d: Query result exceeded maximum size limit", queryNum)

	case isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeConversion}, "Conversion Error:"):
		if m := conversionStringRegex.FindStringSubmatch(msg); len(m) > 1 {
			target := strings.TrimSpace(m[1])
			if !isSafeTargetTypeName(target) {
				target = "<redacted type>"
			}
			return fmt.Sprintf("Error in query %d: Conversion Error: could not convert string <redacted> to %s (consider using TRY_CAST)", queryNum, target)
		}
		if m := conversionGeneralRegex.FindStringSubmatch(msg); len(m) > 1 {
			target := strings.TrimSpace(m[1])
			if !isSafeTargetTypeName(target) {
				target = "<redacted type>"
			}
			return fmt.Sprintf("Error in query %d: Conversion Error: failed to cast value <redacted> to %s (consider using TRY_CAST)", queryNum, target)
		}
		if m := conversionTypeRegex.FindStringSubmatch(msg); len(m) > 1 {
			target := strings.TrimSpace(m[1])
			if !isSafeCastPair(target) {
				return fmt.Sprintf("Error in query %d: Conversion Error: unimplemented type for cast (type details redacted)", queryNum)
			}
			return fmt.Sprintf("Error in query %d: Conversion Error: unimplemented type for cast (%s)", queryNum, target)
		}
		return fmt.Sprintf("Error in query %d: Conversion Error: runtime type conversion failed (value redacted; consider using TRY_CAST)", queryNum)

	case isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeInvalidInput}, "Invalid Input Error:"):
		return fmt.Sprintf("Error in query %d: Invalid Input Error: runtime value parsing failed (value redacted; consider TRY_CAST, TRY_STRPTIME, or json_valid)", queryNum)

	case isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeOutOfRange}, "Out of Range Error:"):
		return fmt.Sprintf("Error in query %d: Out of Range Error: value out of range for target type (value redacted)", queryNum)

	case isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeConstraint}, "Constraint Error:"):
		return fmt.Sprintf("Error in query %d: Constraint Error: data violated a constraint (value redacted)", queryNum)

	case isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeIO, duckdb.ErrorTypeHTTP}, "IO Error:", "HTTP Error:"):
		return fmt.Sprintf("Error in query %d: IO Error: failed accessing external data source (details redacted)", queryNum)

	case isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeOutOfMemory}, "Out of Memory Error:"):
		return fmt.Sprintf("Error in query %d: Out of Memory Error: query exceeded memory limit", queryNum)

	case isDuckDBError(err, msg, []duckdb.ErrorType{duckdb.ErrorTypeInterrupt, duckdb.ErrorTypeTransaction}, "Interrupt Error:", "TransactionContext Error:"):
		return fmt.Sprintf("Error in query %d: Runtime Error: query execution was interrupted", queryNum)

	default:
		return fmt.Sprintf("Error in query %d: Runtime error during query execution (details redacted)", queryNum)
	}
}

// sanitizePostQueryError handles errors raised by Shaper itself outside DuckDB
// query execution (e.g. SQL splitting, allow-list checks, tab/dropdown/axis
// processing), ensuring cell values embedded in Shaper's Go error messages are
// never returned verbatim.
func sanitizePostQueryError(err error) error {
	if errors.Is(err, ErrDynamicDownloadPDFID) {
		return err
	}

	msg := strings.TrimSpace(err.Error())

	// Pre-execution / purely structural Shaper errors (never contain row values).
	safePrefixes := []string{
		"Disallowed SQL statement in query ",
		"Multiple RELOAD queries",
		"maximum tab nesting depth",
		"missing TAB column",
		"missing value column",
		"missing datepicker column",
		"missing DATEPICKER_FROM column",
		"missing DATEPICKER_TO column",
		"missing hint column",
		"invalid variable name ",
		"unclosed ",
		"unterminated ",
		ErrQueryTimeout.Error(),
		ErrQueryResultTooLarge.Error(),
	}
	for _, p := range safePrefixes {
		if strings.HasPrefix(msg, p) {
			return err
		}
	}

	if strings.HasPrefix(msg, "unsupported type: ") {
		if hasStructTypeName(msg) {
			return errors.New("unsupported column type (details redacted)")
		}
		return err
	}

	// Shaper result-processing errors that include row values via "got: %v" or ": %v".
	valueBearingPrefixes := []string{
		"invalid timestamp union value",
		"invalid timestamp value",
		"invalid union value for axis value",
		"invalid union value for dropdown value",
		"invalid string value for dropdown value",
		"invalid union value for dropdown-multi value",
		"invalid string value for dropdown-multi value",
		"invalid union value as first value for default dropdown value",
		"invalid string value as first value for default dropdown value",
		"invalid union value for default dropdown-multi value",
		"invalid string value for default dropdown-multi value",
	}
	for _, p := range valueBearingPrefixes {
		if strings.HasPrefix(msg, p) {
			return fmt.Errorf("%s (value redacted)", p)
		}
	}

	// Fail closed for any unrecognized error.
	return errors.New("Dashboard validation failed while processing query results (details redacted)")
}
