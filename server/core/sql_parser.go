// SPDX-License-Identifier: MPL-2.0

package core

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/duckdb/duckdb-go/v2/mapping"
)

// sqlParser is a dedicated in-memory DuckDB instance used only to run DuckDB's
// own SQL parser. It never executes statements and has no access to user data.
var sqlParser struct {
	once sync.Once
	mu   sync.Mutex
	db   mapping.Database
	conn mapping.Connection
	err  error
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
func countSQLStatements(sql string) (int, error) {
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
		}
	})
	if sqlParser.err != nil {
		return 0, sqlParser.err
	}

	sqlParser.mu.Lock()
	defer sqlParser.mu.Unlock()
	var stmts mapping.ExtractedStatements
	count := mapping.ExtractStatements(sqlParser.conn, sql, &stmts)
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
	// Reject NUL bytes because DuckDB's C API truncates strings at '\x00',
	// whereas Go-side SQL scanners inspect the full string.
	if strings.ContainsRune(sql, 0) {
		return errNulByte
	}
	n, err := countSQLStatements(sql)
	if err != nil {
		return err
	}
	if n <= 1 {
		return nil
	}
	// DuckDB expands a dynamic PIVOT into several statements while parsing, so
	// n > 1 alone does not mean the user wrote several statements. Shaper's
	// splitter only produces statements where every ';' is inside a string
	// literal, quoted identifier or comment. If that agrees with DuckDB,
	// blanking out all ';' cannot change the statement count. If DuckDB treats
	// any of them as a statement separator, the count changes or parsing fails.
	if !strings.Contains(sql, ";") {
		return nil
	}
	n2, err := countSQLStatements(strings.ReplaceAll(sql, ";", " "))
	if err != nil || n2 != n {
		return errMultipleStatements
	}
	return nil
}
