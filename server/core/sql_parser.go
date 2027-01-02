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
	if initErr := initSQLParser(); initErr != nil {
		return false, nil, initErr
	}
	raw, err := serializeSQLAST(sqlStr)
	if err != nil {
		return false, nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return false, nil, err
	}
	if hasErr, _ := parsed["error"].(bool); hasErr {
		return false, nil, nil
	}
	var funcs []string
	collectASTFunctions(parsed, &funcs)
	return true, funcs, nil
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
	// Named arguments on file-reader table functions that can assign arbitrary
	// DuckDB types (including Shaper UNION types) to output columns.
	fileReaderSchemaArgs = map[string]bool{
		"columns":      true,
		"types":        true,
		"dtypes":       true,
		"column_types": true,
		"hive_types":   true,
		"schema":       true,
	}
)

func isFileReaderTableFunction(lowerFnName string) bool {
	return strings.HasPrefix(lowerFnName, "read_csv") ||
		strings.HasPrefix(lowerFnName, "read_json") ||
		strings.HasPrefix(lowerFnName, "read_ndjson") ||
		strings.HasPrefix(lowerFnName, "read_parquet")
}

// classifySQLCustomTypes parses sqlStr using DuckDB's own isolated SQL parser
// (json_serialize_sql) and inspects every CAST type (including typed literals
// such as `SECTION 'Hidden'`, quoted/schema-qualified casts, compound array/
// struct/list/map/UNION casts) and `union_value(...)` call in the AST.
// Non-SELECT statements (e.g. CREATE, PIVOT, EXPLAIN), dynamic type-parsing
// functions (e.g. from_json, json_transform, file readers with schema args),
// or parse errors return parsedOK=false so callers fail closed.
func classifySQLCustomTypes(sqlStr string) sqlCustomTypeInfo {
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
	walkASTForCustomTypes(parsed, &info)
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

func walkASTForCustomTypes(node any, info *sqlCustomTypeInfo) {
	switch v := node.(type) {
	case map[string]any:
		cls, _ := v["class"].(string)
		switch cls {
		case "CAST":
			if castType, ok := v["cast_type"]; ok {
				walkASTTypeNode(castType, info)
			}
		case "FUNCTION":
			if fnName, _ := v["function_name"].(string); fnName != "" {
				lowerFn := strings.ToLower(fnName)
				if dynamicTypeFunctions[lowerFn] {
					info.parsedOK = false
					return
				}
				if lowerFn == "union_value" {
					if children, ok := v["children"].([]any); ok {
						for _, child := range children {
							if childMap, ok := child.(map[string]any); ok {
								if argName := extractNamedArgName(childMap); argName != "" {
									info.recordUnionTag(argName)
								}
							}
						}
					}
				} else if isFileReaderTableFunction(lowerFn) {
					if children, ok := v["children"].([]any); ok {
						for _, child := range children {
							if childMap, ok := child.(map[string]any); ok {
								if argName := extractNamedArgName(childMap); fileReaderSchemaArgs[strings.ToLower(argName)] {
									info.parsedOK = false
									return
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
			walkASTForCustomTypes(child, info)
		}
	case []any:
		for _, elem := range v {
			walkASTForCustomTypes(elem, info)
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

func walkASTTypeNode(node any, info *sqlCustomTypeInfo) {
	typeMap, ok := node.(map[string]any)
	if !ok {
		return
	}
	id, _ := typeMap["id"].(string)
	typeInfo, _ := typeMap["type_info"].(map[string]any)
	if typeInfo == nil {
		return
	}
	if name, _ := typeInfo["name"].(string); name != "" {
		info.recordTypeName(name)
	}
	if name, _ := typeInfo["user_type_name"].(string); name != "" {
		info.recordTypeName(name)
	}
	if alias, _ := typeInfo["alias"].(string); alias != "" {
		info.recordTypeName(alias)
	}
	if childType, ok := typeInfo["child_type"]; ok {
		walkASTTypeNode(childType, info)
	}
	if childTypes, ok := typeInfo["child_types"].([]any); ok {
		isUnion := strings.EqualFold(id, "UNION")
		for _, elem := range childTypes {
			elemMap, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if isUnion {
				if tag, _ := elemMap["first"].(string); tag != "" {
					info.recordUnionTag(tag)
				}
			}
			if second, ok := elemMap["second"]; ok {
				walkASTTypeNode(second, info)
			} else {
				walkASTTypeNode(elemMap, info)
			}
		}
	}
}
