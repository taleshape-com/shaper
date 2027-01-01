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
	if sqlParser.err != nil {
		return 0, sqlParser.err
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
	// Ensure sqlParser is initialized.
	if _, initErr := countSQLStatements("SELECT 1"); initErr != nil {
		return false, nil, initErr
	}
	sqlParser.astMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), sqlASTParseTimeout)
	var raw string
	err = sqlParser.astStmt.QueryRowContext(ctx, sqlStr).Scan(&raw)
	cancel()
	sqlParser.astMu.Unlock()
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
