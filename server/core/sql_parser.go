// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/duckdb/duckdb-go/v2/mapping"
)

const sqlASTParseTimeout = 5 * time.Second

// sqlParser is a dedicated in-memory DuckDB instance used only to run DuckDB's
// own SQL parser. It never executes statements and has no access to user data.
var sqlParser struct {
	once    sync.Once
	mu      sync.Mutex
	db      mapping.Database
	conn    mapping.Connection
	astMu   sync.Mutex
	astDB   *sql.DB
	astStmt *sql.Stmt
	err     error
}

var (
	errMultipleStatements = errors.New("SQL contains more than one statement")
	errNulByte            = errors.New("SQL contains NUL byte")
)

func initSQLParser() error {
	sqlParser.once.Do(func() {
		var errMsg string
		var config mapping.Config
		if mapping.CreateConfig(&config) == mapping.StateError {
			sqlParser.err = errors.New("failed to create DuckDB parser config")
			return
		}
		defer mapping.DestroyConfig(&config)
		// The parser instance needs no resources and must not touch the filesystem.
		for k, v := range map[string]string{
			"threads":                      "1",
			"enable_external_access":       "false",
			"autoload_known_extensions":    "false",
			"autoinstall_known_extensions": "false",
		} {
			if mapping.SetConfig(config, k, v) == mapping.StateError {
				sqlParser.err = fmt.Errorf("failed to set DuckDB parser config %s", k)
				return
			}
		}
		if mapping.OpenExt(":memory:", &sqlParser.db, config, &errMsg) == mapping.StateError {
			sqlParser.err = fmt.Errorf("failed to open DuckDB parser instance: %s", errMsg)
			return
		}
		if mapping.Connect(sqlParser.db, &sqlParser.conn) == mapping.StateError {
			mapping.Close(&sqlParser.db)
			sqlParser.err = errors.New("failed to connect to DuckDB parser instance")
			return
		}
		astDB, err := sql.Open("duckdb", ":memory:?threads=1&memory_limit=64MB&enable_external_access=false&autoload_known_extensions=false&autoinstall_known_extensions=false")
		if err != nil {
			mapping.Disconnect(&sqlParser.conn)
			mapping.Close(&sqlParser.db)
			sqlParser.err = fmt.Errorf("failed to open DuckDB AST parser instance: %w", err)
			return
		}
		astDB.SetMaxOpenConns(1)
		astStmt, err := astDB.Prepare("SELECT CAST(json_serialize_sql(CAST($1 AS VARCHAR)) AS VARCHAR)")
		if err != nil {
			_ = astDB.Close()
			mapping.Disconnect(&sqlParser.conn)
			mapping.Close(&sqlParser.db)
			sqlParser.err = fmt.Errorf("failed to prepare DuckDB AST parser query: %w", err)
			return
		}
		sqlParser.astDB = astDB
		sqlParser.astStmt = astStmt
	})
	return sqlParser.err
}

// countSQLStatements returns how many statements DuckDB's parser finds in sql.
//
// Shaper splits SQL into statements itself and checks each statement against
// an allow-list. DuckDB, however, executes every statement in the string it is
// given. Using DuckDB's parser to confirm that a split statement really is a
// single statement makes the allow-list independent of any mismatch between
// Shaper's splitter and DuckDB's lexer (string literal syntax, comments, ...).
//
// A parse error is returned as an error. It only describes the submitted SQL.
func countSQLStatements(sqlStr string) (int, error) {
	if err := initSQLParser(); err != nil {
		return 0, err
	}

	sqlParser.mu.Lock()
	defer sqlParser.mu.Unlock()
	var stmts mapping.ExtractedStatements
	count := mapping.ExtractStatements(sqlParser.conn, sqlStr, &stmts)
	defer mapping.DestroyExtracted(&stmts)
	if count == 0 {
		if errMsg := mapping.ExtractStatementsError(stmts); errMsg != "" {
			return 0, errors.New(errMsg)
		}
		return 0, nil
	}
	return int(count), nil
}

// checkSingleStatement returns an error unless DuckDB executes sql as a single
// statement written by the user. Parse errors are returned as-is (fail closed).
func checkSingleStatement(sql string) error {
	_, err := checkSingleStatementWithPivotInfo(sql)
	return err
}

// checkSingleStatementWithPivotInfo validates that sql is a single user-written
// statement and also reports whether DuckDB's parser expanded a dynamic PIVOT
// clause into multiple internal statements (n > 1 with no ';' statement split).
func checkSingleStatementWithPivotInfo(sql string) (expandedDynamicPivot bool, err error) {
	// Reject NUL bytes because DuckDB's C API truncates strings at '\x00',
	// whereas Go-side SQL scanners inspect the full string.
	if strings.ContainsRune(sql, 0) {
		return false, errNulByte
	}
	n, err := countSQLStatements(sql)
	if err != nil {
		return false, err
	}
	if n <= 1 {
		return false, nil
	}
	// DuckDB expands a dynamic PIVOT into several statements while parsing, so
	// n > 1 alone does not mean the user wrote several statements. Shaper's
	// splitter only produces statements where every ';' is inside a string
	// literal, quoted identifier or comment. If that agrees with DuckDB,
	// blanking out all ';' cannot change the statement count. If DuckDB treats
	// any of them as a statement separator, the count changes or parsing fails.
	if !strings.Contains(sql, ";") {
		return true, nil
	}
	n2, err := countSQLStatements(strings.ReplaceAll(sql, ";", " "))
	if err != nil || n2 != n {
		return false, errMultipleStatements
	}
	return true, nil
}

// inspectSQLAST uses DuckDB's own SQL parser (json_serialize_sql) on the
// isolated, data-free parser instance to check whether DuckDB parses sql as a
// SELECT statement and to collect every function call identifier in the AST.
// When DuckDB parses a non-SELECT statement (e.g. INSERT, UPDATE, DELETE,
// CREATE, PIVOT, EXPLAIN), isSelect is false and funcNames is nil.
func inspectSQLAST(sqlStr string) (isSelect bool, funcNames []string, err error) {
	isSelect, funcNames, _, err = inspectSelectAST(sqlStr)
	return isSelect, funcNames, err
}

// inspectSelectAST parses sqlStr using DuckDB's isolated SQL parser and returns
// whether it is a SELECT statement, all function call identifiers in the AST,
// and—when the outermost SELECT has no STAR/COLUMNS expansion and defines
// duplicate explicit column aliases (e.g. multiple unnamed `#barchart` columns)—
// the ordered list of top-level aliases so query wrappers can preserve exact
// duplicate column names without DuckDB renaming them to `name_1`.
func inspectSelectAST(sqlStr string) (isSelect bool, funcNames []string, dupAliases []string, err error) {
	if initErr := initSQLParser(); initErr != nil {
		return false, nil, nil, initErr
	}
	raw, err := serializeSQLAST(sqlStr)
	if err != nil {
		return false, nil, nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return false, nil, nil, err
	}
	if hasErr, _ := parsed["error"].(bool); hasErr {
		return false, nil, nil, nil
	}
	var funcs []string
	collectASTFunctions(parsed, &funcs)
	dupAliases = extractDuplicateTopLevelAliases(parsed)
	return true, funcs, dupAliases, nil
}

func extractDuplicateTopLevelAliases(parsed map[string]any) []string {
	stmts, ok := parsed["statements"].([]any)
	if !ok || len(stmts) != 1 {
		return nil
	}
	stmt, ok := stmts[0].(map[string]any)
	if !ok {
		return nil
	}
	node, ok := stmt["node"].(map[string]any)
	if !ok {
		return nil
	}
	// For UNION/INTERSECT/EXCEPT, DuckDB derives output column names from the
	// leftmost SELECT_NODE (except UNION BY NAME which can merge extra columns).
	for depth := 0; depth < 64 && node != nil; depth++ {
		nodeType, _ := node["type"].(string)
		if nodeType == "SELECT_NODE" {
			break
		}
		if nodeType == "SET_OPERATION_NODE" {
			if setopType, _ := node["setop_type"].(string); setopType == "UNION_BY_NAME" {
				return nil
			}
			left, _ := node["left"].(map[string]any)
			if left == nil {
				if children, ok := node["children"].([]any); ok && len(children) > 0 {
					left, _ = children[0].(map[string]any)
				}
			}
			node = left
			continue
		}
		return nil
	}
	if node == nil {
		return nil
	}
	selectList, ok := node["select_list"].([]any)
	if !ok || len(selectList) < 2 {
		return nil
	}
	aliases := make([]string, len(selectList))
	seen := make(map[string]bool, len(selectList))
	hasDup := false
	for i, item := range selectList {
		expr, ok := item.(map[string]any)
		if !ok {
			return nil
		}
		// Any STAR / COLUMNS(...) or UNNEST(...) expression (even nested inside
		// a function/operator, outside subqueries) can expand 1 select_list item
		// into 0 or multiple output columns, so positional projection counts
		// would not match.
		if exprMayExpandColumns(expr) {
			return nil
		}
		alias, _ := expr["alias"].(string)
		aliases[i] = alias
		effectiveName := alias
		if effectiveName == "" {
			if cls, _ := expr["class"].(string); cls == "COLUMN_REF" {
				if colNames, ok := expr["column_names"].([]any); ok && len(colNames) > 0 {
					if last, _ := colNames[len(colNames)-1].(string); last != "" {
						effectiveName = last
					}
				}
			}
		}
		if effectiveName != "" {
			key := strings.ToLower(effectiveName)
			if seen[key] {
				hasDup = true
			}
			seen[key] = true
		}
	}
	if !hasDup {
		return nil
	}
	return aliases
}

// exprMayExpandColumns reports whether a top-level SELECT projection expression
// can expand into zero or multiple output columns (via STAR / COLUMNS(...) or
// UNNEST(...)). It does not descend into nested SUBQUERY nodes because scalar
// subqueries like `(SELECT COUNT(*))` always produce a single column.
func exprMayExpandColumns(node any) bool {
	switch v := node.(type) {
	case map[string]any:
		cls, _ := v["class"].(string)
		if cls == "SUBQUERY" {
			return false
		}
		if cls == "STAR" {
			return true
		}
		if cls == "FUNCTION" {
			if fnName, _ := v["function_name"].(string); strings.EqualFold(fnName, "unnest") {
				return true
			}
		}
		for _, child := range v {
			if exprMayExpandColumns(child) {
				return true
			}
		}
	case []any:
		for _, elem := range v {
			if exprMayExpandColumns(elem) {
				return true
			}
		}
	}
	return false
}

func collectASTFunctions(node any, out *[]string) {
	switch v := node.(type) {
	case map[string]any:
		if cls, _ := v["class"].(string); cls == "FUNCTION" {
			if name, ok := v["function_name"].(string); ok && name != "" {
				*out = append(*out, name)
			}
		}
		for _, child := range v {
			collectASTFunctions(child, out)
		}
	case []any:
		for _, elem := range v {
			collectASTFunctions(elem, out)
		}
	}
}

type sqlCustomTypeInfo struct {
	parsedOK        bool
	hasVarOrControl bool
	hasDataDownload bool
	hasPDFDownload  bool
	hasStar         bool
	downloadTypes   map[string]bool
}

func (info sqlCustomTypeInfo) hasDownloadType(downloadType string) bool {
	return info.downloadTypes[strings.ToLower(downloadType)]
}

var (
	varOrControlTypeSet = map[string]bool{
		"DROPDOWN":        true,
		"DROPDOWN_MULTI":  true,
		"DATEPICKER":      true,
		"DATEPICKER_FROM": true,
		"DATEPICKER_TO":   true,
		"INPUT":           true,
		"TAB":             true,
		"TAB_END":         true,
		"SECTION":         true,
	}
	dataDownloadTypeToFormat = map[string]string{
		"DOWNLOAD_CSV":  "csv",
		"DOWNLOAD_XLSX": "xlsx",
		"DOWNLOAD_JSON": "json",
	}
	varOrControlUnionTagSet = map[string]bool{
		"dropdown_varchar":            true,
		"dropdown_multi_varchar":      true,
		"datepicker_date":             true,
		"datepicker_timestamp":        true,
		"datepicker_timestamptz":      true,
		"datepicker_from_date":        true,
		"datepicker_from_timestamp":   true,
		"datepicker_from_timestamptz": true,
		"datepicker_to_date":          true,
		"datepicker_to_timestamp":     true,
		"datepicker_to_timestamptz":   true,
		"input_varchar":               true,
		"tab_varchar":                 true,
		"tab_end_varchar":             true,
		"section_varchar":             true,
	}
	dataDownloadUnionTagToFormat = map[string]string{
		"download_csv_varchar":  "csv",
		"download_xlsx_varchar": "xlsx",
		"download_json_varchar": "json",
	}
	// Functions that parse arbitrary DuckDB type strings at bind time without
	// producing a CAST node in the SQL AST. Queries calling these fail closed.
	dynamicTypeFunctions = map[string]bool{
		"from_json":             true,
		"from_json_strict":      true,
		"json_transform":        true,
		"json_transform_strict": true,
	}
	// External file-reader and remote table functions whose output schema comes
	// from outside DuckDB's local catalog (e.g. CSV/Parquet headers or remote
	// tables that could define `#section` or `#dropdown` column names).
	externalSchemaTableFunctions = map[string]bool{
		"parquet_scan":            true,
		"read_xlsx":               true,
		"st_read":                 true,
		"iceberg_scan":            true,
		"delta_scan":              true,
		"sqlite_scan":             true,
		"mysql_scan":              true,
		"mysql_query":             true,
		"postgres_scan":           true,
		"postgres_scan_pushdown":  true,
		"postgres_query":          true,
		"query_table":             true,
	}
)

func isFileReaderTableFunction(lowerFnName string) bool {
	return strings.HasPrefix(lowerFnName, "read_csv") ||
		strings.HasPrefix(lowerFnName, "read_json") ||
		strings.HasPrefix(lowerFnName, "read_ndjson") ||
		strings.HasPrefix(lowerFnName, "read_parquet") ||
		externalSchemaTableFunctions[lowerFnName]
}

// classifySQLCustomTypes parses sqlStr using DuckDB's own isolated SQL parser
// (json_serialize_sql) and inspects both column-name `#tag` aliases/references
// and (when allowTypeTags is true) legacy CAST types (including typed literals
// such as `SECTION 'Hidden'`, quoted/schema-qualified casts, compound array/
// struct/list/map/UNION casts) and `union_value(...)` calls in the AST.
// Non-SELECT statements (e.g. CREATE, PIVOT, EXPLAIN), dynamic type-parsing
// functions (e.g. from_json, json_transform, file readers with schema args),
// malformed `#tag` column aliases, or parse errors return parsedOK=false so
// callers fail closed.
func classifySQLCustomTypes(sqlStr string) sqlCustomTypeInfo {
	return classifySQLCustomTypesWithOptions(sqlStr, true)
}

func classifySQLCustomTypesWithOptions(sqlStr string, allowTypeTags bool) sqlCustomTypeInfo {
	var info sqlCustomTypeInfo
	if err := initSQLParser(); err != nil {
		return info
	}
	raw, err := serializeSQLAST(sqlStr)
	if err != nil {
		return info
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return info
	}
	if hasErr, ok := parsed["error"].(bool); !ok || hasErr {
		return info
	}
	info.parsedOK = true
	walkASTForCustomTypes(parsed, &info, allowTypeTags)
	return info
}

func serializeSQLAST(sqlStr string) (string, error) {
	sqlParser.astMu.Lock()
	defer sqlParser.astMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), sqlASTParseTimeout)
	defer cancel()
	var raw string
	err := sqlParser.astStmt.QueryRowContext(ctx, sqlStr).Scan(&raw)
	return raw, err
}

func (info *sqlCustomTypeInfo) recordTypeName(rawName string) {
	upper := strings.ToUpper(strings.TrimSpace(rawName))
	if varOrControlTypeSet[upper] {
		info.hasVarOrControl = true
		return
	}
	if dlType, ok := dataDownloadTypeToFormat[upper]; ok {
		info.hasDataDownload = true
		if info.downloadTypes == nil {
			info.downloadTypes = make(map[string]bool)
		}
		info.downloadTypes[dlType] = true
		return
	}
	if upper == "DOWNLOAD_PDF" {
		info.hasPDFDownload = true
		if info.downloadTypes == nil {
			info.downloadTypes = make(map[string]bool)
		}
		info.downloadTypes["pdf"] = true
	}
}

func (info *sqlCustomTypeInfo) recordUnionTag(rawTag string) {
	lower := strings.ToLower(strings.TrimSpace(rawTag))
	if varOrControlUnionTagSet[lower] {
		info.hasVarOrControl = true
		return
	}
	if dlType, ok := dataDownloadUnionTagToFormat[lower]; ok {
		info.hasDataDownload = true
		if info.downloadTypes == nil {
			info.downloadTypes = make(map[string]bool)
		}
		info.downloadTypes[dlType] = true
		return
	}
	if lower == "download_pdf_varchar" {
		info.hasPDFDownload = true
		if info.downloadTypes == nil {
			info.downloadTypes = make(map[string]bool)
		}
		info.downloadTypes["pdf"] = true
	}
}

func (info *sqlCustomTypeInfo) recordColumnNameTag(rawName string) {
	canonical, _, _, _, isTag, err := parseColumnTagName(rawName)
	if !isTag {
		return
	}
	if err != nil {
		// Fail closed on malformed #tag aliases so they execute and surface
		// their validation error rather than being silently skipped.
		info.parsedOK = false
		return
	}
	info.recordTypeName(canonical)
}

func walkASTForCustomTypes(node any, info *sqlCustomTypeInfo, allowTypeTags bool) {
	if !info.parsedOK {
		return
	}
	switch v := node.(type) {
	case map[string]any:
		// Fail closed on inline/top-level PIVOT and UNPIVOT nodes because their
		// output column names are synthesized dynamically from data/values.
		if nodeType, _ := v["type"].(string); nodeType == "PIVOT" {
			info.parsedOK = false
			return
		} else if nodeType == "BASE_TABLE" {
			// File replacement scans (e.g. SELECT * FROM 'file.csv') serialize as
			// BASE_TABLE with a path/filename as table_name; fail closed because
			// external file headers can define `#section`/`#dropdown` column names.
			if tblName, _ := v["table_name"].(string); strings.ContainsAny(tblName, "./\\*:") {
				info.parsedOK = false
				return
			}
		}

		// Inspect column-name #tag aliases across SELECT items, CTE/VALUES column
		// alias lists, STAR RENAME mappings, and direct column references.
		if alias, _ := v["alias"].(string); alias != "" {
			info.recordColumnNameTag(alias)
			if !info.parsedOK {
				return
			}
		}
		for _, aliasListKey := range []string{"column_name_alias", "aliases"} {
			if aliases, ok := v[aliasListKey].([]any); ok {
				for _, a := range aliases {
					if name, _ := a.(string); name != "" {
						info.recordColumnNameTag(name)
						if !info.parsedOK {
							return
						}
					}
				}
			}
		}
		if renameList, ok := v["rename_list"].([]any); ok {
			for _, entry := range renameList {
				if entryMap, ok := entry.(map[string]any); ok {
					if name, _ := entryMap["value"].(string); name != "" {
						info.recordColumnNameTag(name)
						if !info.parsedOK {
							return
						}
					}
				}
			}
		}

		cls, _ := v["class"].(string)
		switch cls {
		case "STAR":
			info.hasStar = true
			// COLUMNS('regex') AS '#\1' can synthesize `#tag` aliases dynamically
			// at bind time; fail closed when a COLUMNS expression has an alias.
			if isColumns, _ := v["columns"].(bool); isColumns {
				if alias, _ := v["alias"].(string); alias != "" {
					info.parsedOK = false
					return
				}
			}
		case "COLUMN_REF":
			if colNames, ok := v["column_names"].([]any); ok {
				for _, cn := range colNames {
					if name, _ := cn.(string); name != "" {
						info.recordColumnNameTag(name)
						if !info.parsedOK {
							return
						}
					}
				}
			}
		case "CAST":
			if castType, ok := v["cast_type"]; ok {
				walkASTTypeNode(castType, info, allowTypeTags)
			}
		case "FUNCTION":
			if fnName, _ := v["function_name"].(string); fnName != "" {
				lowerFn := strings.ToLower(fnName)
				// Fail closed on dynamic type-parsing functions (e.g. from_json),
				// UNNEST (which can expand STRUCT("#section" VARCHAR) fields into
				// top-level columns), and external file/remote table functions
				// (whose headers/schemas come from outside the local catalog).
				if dynamicTypeFunctions[lowerFn] || lowerFn == "unnest" || isFileReaderTableFunction(lowerFn) {
					info.parsedOK = false
					return
				}
				if allowTypeTags && lowerFn == "union_value" {
					if children, ok := v["children"].([]any); ok {
						for _, child := range children {
							if childMap, ok := child.(map[string]any); ok {
								if argName := extractNamedArgName(childMap); argName != "" {
									info.recordUnionTag(argName)
								}
							}
						}
					}
				}
			}
		}
		for k, child := range v {
			if cls == "CAST" && k == "cast_type" {
				continue
			}
			walkASTForCustomTypes(child, info, allowTypeTags)
		}
	case []any:
		for _, elem := range v {
			walkASTForCustomTypes(elem, info, allowTypeTags)
		}
	}
}

// extractNamedArgName returns the parameter name for either `name := expr`
// (stored in `alias`) or `name = expr` (stored as a `COMPARE_EQUAL` with a
// single-part `COLUMN_REF` on the left).
func extractNamedArgName(childMap map[string]any) string {
	if alias, _ := childMap["alias"].(string); alias != "" {
		return alias
	}
	if cls, _ := childMap["class"].(string); cls == "COMPARISON" {
		if typ, _ := childMap["type"].(string); typ == "COMPARE_EQUAL" {
			if left, ok := childMap["left"].(map[string]any); ok {
				if leftCls, _ := left["class"].(string); leftCls == "COLUMN_REF" {
					if colNames, ok := left["column_names"].([]any); ok && len(colNames) == 1 {
						if name, ok := colNames[0].(string); ok {
							return name
						}
					}
				}
			}
		}
	}
	return ""
}

func walkASTTypeNode(node any, info *sqlCustomTypeInfo, allowTypeTags bool) {
	if !info.parsedOK {
		return
	}
	typeMap, ok := node.(map[string]any)
	if !ok {
		return
	}
	id, _ := typeMap["id"].(string)
	typeInfo, _ := typeMap["type_info"].(map[string]any)
	if typeInfo == nil {
		return
	}
	if allowTypeTags {
		if name, _ := typeInfo["name"].(string); name != "" {
			info.recordTypeName(name)
		}
		if name, _ := typeInfo["user_type_name"].(string); name != "" {
			info.recordTypeName(name)
		}
		if alias, _ := typeInfo["alias"].(string); alias != "" {
			info.recordTypeName(alias)
		}
	}
	if childType, ok := typeInfo["child_type"]; ok {
		walkASTTypeNode(childType, info, allowTypeTags)
	}
	if childTypes, ok := typeInfo["child_types"].([]any); ok {
		isUnion := strings.EqualFold(id, "UNION")
		isStruct := strings.EqualFold(id, "STRUCT")
		for _, elem := range childTypes {
			elemMap, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if isUnion && allowTypeTags {
				if tag, _ := elemMap["first"].(string); tag != "" {
					info.recordUnionTag(tag)
				}
			} else if isStruct {
				if fieldName, _ := elemMap["first"].(string); fieldName != "" {
					info.recordColumnNameTag(fieldName)
					if !info.parsedOK {
						return
					}
				}
			}
			if second, ok := elemMap["second"]; ok {
				walkASTTypeNode(second, info, allowTypeTags)
			} else {
				walkASTTypeNode(elemMap, info, allowTypeTags)
			}
		}
	}
}
