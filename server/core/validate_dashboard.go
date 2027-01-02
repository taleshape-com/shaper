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
	unionTypeStartRegex     = regexp.MustCompile(`(?i)\bUNION\s*\(`)
	columnTagInErrorRegex   = regexp.MustCompile(`#[a-z][a-z0-9.-]*`)
	safeBuiltinUnionMembers = func() map[string]bool {
		m := make(map[string]bool)
		for _, t := range dbTypes {
			for _, match := range doubleQuotedIdentRegex.FindAllStringSubmatch(t.Definition, -1) {
				if len(match) > 1 {
					m[strings.ToLower(match[1])] = true
				}
			}
		}
		return m
	}()
	pragmaFuncCallRegex     = regexp.MustCompile(`(?i)\bpragma_[a-z0-9_]+\s*\(`)
	externalTableFuncRegex  = regexp.MustCompile(`(?i)\b(?:read_csv(?:_auto)?|read_json(?:_auto|_objects)?|read_ndjson(?:_auto|_objects)?|read_parquet|parquet_scan|read_xlsx|st_read|iceberg_scan|delta_scan|sqlite_scan|mysql_scan|mysql_query|postgres_scan(?:_pushdown)?|postgres_query)\s*\(`)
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
	"pragma_show",
	"duckdb_table_sample",
	"struct_extract",
	"from_json",
	"from_json_strict",
	"json_transform",
	"json_transform_strict",
}

func hasStructTypeName(s string) bool {
	if structTypeRegex.MatchString(s) {
		return true
	}
	// Allow only Shaper's own built-in UNION definitions (e.g. RELOAD, DATEPICKER)
	// in compile-time cast errors; any custom/dynamic UNION(...) can embed secret
	// data in member names and must be redacted fail-closed.
	search := s
	for {
		loc := unionTypeStartRegex.FindStringIndex(search)
		if loc == nil {
			return false
		}
		openIdx := loc[1] - 1
		depth := 0
		endIdx := -1
		for i := openIdx; i < len(search); i++ {
			if search[i] == '"' || search[i] == '\'' {
				quote := search[i]
				i++
				for i < len(search) {
					if search[i] == quote {
						if i+1 < len(search) && search[i+1] == quote {
							i += 2
							continue
						}
						break
					}
					i++
				}
				continue
			}
			if search[i] == '(' {
				depth++
			} else if search[i] == ')' {
				depth--
				if depth == 0 {
					endIdx = i + 1
					break
				}
			}
		}
		if endIdx < 0 {
			return true
		}
		inner := strings.TrimSpace(search[openIdx+1 : endIdx-1])
		if !isSafeBuiltinUnionMembers(inner) {
			return true
		}
		search = search[endIdx:]
	}
}

func isSafeBuiltinUnionMembers(inner string) bool {
	if inner == "" {
		return false
	}
	for _, part := range strings.Split(inner, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return false
		}
		var name, typ string
		if strings.HasPrefix(part, `"`) {
			closeQ := strings.IndexByte(part[1:], '"')
			if closeQ < 0 {
				return false
			}
			name = part[1 : 1+closeQ]
			typ = strings.TrimSpace(part[2+closeQ:])
		} else {
			sp := strings.IndexAny(part, " \t")
			if sp <= 0 {
				return false
			}
			name = part[:sp]
			typ = strings.TrimSpace(part[sp+1:])
		}
		if !safeBuiltinUnionMembers[strings.ToLower(name)] {
			return false
		}
		upperTyp := strings.ToUpper(strings.TrimSuffix(typ, "[]"))
		if !safeBaseDuckDBTypes[upperTyp] && !decimalTypeRegex.MatchString(upperTyp) {
			return false
		}
	}
	return true
}

func usesDynamicCatalogLookup(sqlString string) bool {
	lower := strings.ToLower(stripStringsAndComments(util.NormalizeSQLUnicodeSpaces(sqlString)))
	if pragmaFuncCallRegex.MatchString(lower) || externalTableFuncRegex.MatchString(lower) {
		return true
	}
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
	_, err := ValidateDashboardWithResult(app, ctx, content, opts)
	return err
}

// ValidateDashboardWithResult validates a Shaper dashboard SQL document and also
// reports whether runtime execution detected legacy SQL type-tag syntax (e.g. via
// DuckDB views or macros).
func ValidateDashboardWithResult(app *App, ctx context.Context, content string, opts ValidateOptions) (bool, error) {
	if app.NoCustomSQL {
		return false, fmt.Errorf("custom SQL is disabled")
	}
	if !opts.RedactDataErrors && !opts.StaticOnly {
		res, err := QueryDashboard(app, ctx, DashboardQuery{
			Content: content,
			ID:      "validate",
		}, nil, nil)
		return res.UsesLegacySyntax, err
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
			if usesPivot {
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
				if staticErr := validateStaticOnlyProjections(queryNum, sqlString); staticErr != nil {
					return nil, nil, staticErr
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

	res, err := queryDashboardWithOptions(app, ctx, DashboardQuery{
		Content: content,
		ID:      "validate",
	}, nil, nil, makeRunner)
	if err == nil {
		return res.UsesLegacySyntax, nil
	}

	var safeErr *safeValidationError
	if errors.As(err, &safeErr) {
		return res.UsesLegacySyntax, errors.New(safeErr.msg)
	}
	if !opts.RedactDataErrors {
		return res.UsesLegacySyntax, err
	}
	return res.UsesLegacySyntax, sanitizePostQueryError(err, content, taintedByPivot || taintedByDynamicLookup)
}

func validateStaticOnlyProjections(queryNum int, sqlString string) error {
	projs := extractTopLevelSelectProjections(sqlString)
	if len(projs) == 0 {
		return nil
	}
	hasDownloadPDF := false
	var idIndices []int
	for idx, p := range projs {
		if !p.has || !strings.HasPrefix(p.alias, "#") {
			continue
		}
		canon, _, _, displayName, isTag, err := parseColumnTagName(p.alias)
		if err != nil {
			return fmt.Errorf("Error in query %d: %w", queryNum, err)
		}
		if !isTag {
			continue
		}
		switch canon {
		case "DROPDOWN", "DROPDOWN_MULTI", "DATEPICKER", "DATEPICKER_FROM", "DATEPICKER_TO", "INPUT":
			if !util.IsValidVariableName(displayName) {
				return fmt.Errorf("Error in query %d: invalid variable name %q: must match [a-zA-Z_][a-zA-Z0-9_]* (max 64 chars)", queryNum, displayName)
			}
		case "TAB":
			if displayName != "" && !util.IsValidVariableName(displayName) {
				return fmt.Errorf("Error in query %d: invalid variable name %q: must match [a-zA-Z_][a-zA-Z0-9_]* (max 64 chars)", queryNum, displayName)
			}
		case "DOWNLOAD_PDF":
			hasDownloadPDF = true
		case "ID":
			idIndices = append(idIndices, idx)
		}
	}
	if hasDownloadPDF && len(idIndices) > 0 {
		for _, idIdx := range idIndices {
			if _, err := extractStaticDownloadPDFID(sqlString, idIdx, len(projs)); err != nil {
				return fmt.Errorf("Error in query %d: %w", queryNum, err)
			}
		}
	}
	return nil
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
		if dynamicLookup {
			return fmt.Sprintf("Error in query %d: Conversion Error: incompatible type for cast (details redacted)", queryNum)
		}
		if hasStructTypeName(msg) {
			return fmt.Sprintf("Error in query %d: Conversion Error: incompatible type for cast (STRUCT/UNION type details redacted)", queryNum)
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
func sanitizePostQueryError(err error, sqlContent string, tainted bool) error {
	if errors.Is(err, ErrDynamicDownloadPDFID) {
		return err
	}

	msg := strings.TrimSpace(err.Error())

	// Unwrap optional "Error in query N: " prefix so structural Shaper tag/type
	// validation errors pass through cleanly while still redacting dynamic PIVOT names.
	queryPrefix := ""
	inner := msg
	if strings.HasPrefix(msg, "Error in query ") {
		if idx := strings.Index(msg, ": "); idx > 0 {
			queryPrefix = msg[:idx+2]
			inner = msg[idx+2:]
		}
	}

	// Pre-execution / purely structural Shaper errors (never contain row values).
	safePrefixes := []string{
		"Disallowed SQL statement in query ",
		"Multiple RELOAD queries",
		"maximum tab nesting depth",
		"#tab queries must declare",
		"#tab.end must be written",
		"#tab.end follows a query that may produce",
		"side-effect statements cannot open or close tabs",
		"query in inactive tab did not produce a valid #tab or #tab.end result",
		"missing TAB column",
		"missing value column",
		"missing datepicker column",
		"missing DATEPICKER_FROM column",
		"missing DATEPICKER_TO column",
		"missing hint column",
		"unclosed ",
		"unterminated ",
		ErrQueryTimeout.Error(),
		ErrQueryResultTooLarge.Error(),
	}
	for _, p := range safePrefixes {
		if strings.HasPrefix(msg, p) || strings.HasPrefix(inner, p) {
			return err
		}
	}

	// Collapse runtime #boxplot cell validation details so cell shapes/fields never leak.
	if strings.HasPrefix(inner, "invalid #boxplot") {
		return fmt.Errorf("%sinvalid #boxplot value (details redacted)", queryPrefix)
	}

	// Collapse runtime column-tag value errors; only keep #tag name if untainted & literal.
	if strings.HasPrefix(inner, "incompatible value for column tag ") {
		if !tainted {
			if tag := columnTagInErrorRegex.FindString(inner); tag != "" && sqlHasLiteralColumnTag(sqlContent, tag) {
				return fmt.Errorf("%sincompatible value for column tag %s (details redacted)", queryPrefix, tag)
			}
		}
		return fmt.Errorf("%sincompatible value for column tag (details redacted)", queryPrefix)
	}

	// Structural column-tag errors: only pass through when untainted and the #tag
	// appears as a literal top-level SELECT projection alias in sqlContent.
	if strings.HasPrefix(inner, "invalid column tag") ||
		strings.HasPrefix(inner, "column tag #") ||
		strings.HasPrefix(inner, "incompatible type for column tag ") ||
		strings.HasPrefix(inner, "invalid modifier combination on column tag ") {
		if !tainted {
			if strings.HasPrefix(inner, "invalid column tag syntax:") {
				return err
			}
			if tag := columnTagInErrorRegex.FindString(inner); tag != "" && sqlHasLiteralColumnTag(sqlContent, tag) {
				return err
			}
		}
		return fmt.Errorf("%sinvalid or incompatible column tag (details redacted)", queryPrefix)
	}

	// Mixed-syntax conflict error: strip column index N so table column counts or
	// PIVOT column positions are never disclosed under RedactDataErrors.
	if strings.HasPrefix(inner, "column ") && strings.Contains(inner, "cannot combine type-tag syntax") {
		return fmt.Errorf("%scolumn cannot combine type-tag syntax with column-name tag syntax", queryPrefix)
	}

	// Duplicate modifier errors: only pass through when untainted and the #tag
	// appears as a literal top-level SELECT projection alias in sqlContent.
	if strings.HasPrefix(inner, "duplicate modifier ") {
		if !tainted {
			if tag := columnTagInErrorRegex.FindString(inner); tag != "" && sqlHasLiteralColumnTag(sqlContent, tag) {
				return err
			}
		}
		return fmt.Errorf("%sduplicate modifier on column tag (details redacted)", queryPrefix)
	}

	// Invalid variable name errors: redact whenever tainted by PIVOT/dynamic lookup
	// or when the reported name is not a literal top-level SELECT alias in the SQL.
	if strings.HasPrefix(msg, "invalid variable name ") || strings.HasPrefix(inner, "invalid variable name ") {
		if !tainted {
			if m := doubleQuotedIdentRegex.FindStringSubmatch(inner); len(m) > 1 && sqlHasLiteralVarName(sqlContent, m[1]) {
				return err
			}
		}
		return fmt.Errorf("%sinvalid variable name (name redacted)", queryPrefix)
	}

	if strings.HasPrefix(msg, "unsupported type: ") {
		if tainted || hasStructTypeName(msg) {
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
		"invalid union value for default dropdown value",
		"invalid string value for default dropdown value",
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
