// SPDX-License-Identifier: MPL-2.0

package core

import (
	"errors"
	"shaper/server/util"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tricky SQL inputs where a naive splitter disagrees with DuckDB's lexer.
var splitterCorpus = []string{
	`CREATE TEMP MACRO m() AS E'\'x'; CREATE TABLE t (a INT); SELECT 1, E'\'x'`,
	`SELECT e'\\'; SELECT 2`,
	`SELECT xe'\'; SELECT 2`,
	`SELECT x$e'\'; SELECT 2`,
	`SELECT 'a\'; SELECT 2`,
	`SELECT E'a''b;c'; SELECT 2`,
	"SELECT $q$ ' $q$; CREATE TABLE t (a INT); SELECT $r$ ' $r$",
	"SELECT $$ ; ' $$; SELECT 2",
	"SELECT $a$ $A$ ; $a$; SELECT 2",
	"SELECT $_a1$ ; $_a1$; SELECT 2",
	"SELECT 1 AS x$$, 'a;b'; SELECT 2",
	"SELECT 1 AS a$b$, 'a;b'; SELECT $b$;$b$",
	`SELECT 1 AS "it's"; SELECT 2, 'x'`,
	`SELECT 1 AS "a"";b"; SELECT 2`,
	"SELECT /* ; ' /* nested ; */ */ 1; SELECT 2",
	"SELECT $1, $2; SELECT 3",
	"PIVOT (SELECT 'a;b' AS k, 1 AS v) ON k USING sum(v); SELECT 2",
}

// TestSplitterAgreesWithDuckDB checks that every statement produced by
// Shaper's splitter is a single statement for DuckDB, and that the splitter
// finds the same statements as DuckDB for the whole input.
func TestSplitterAgreesWithDuckDB(t *testing.T) {
	for _, sql := range splitterCorpus {
		t.Run(sql, func(t *testing.T) {
			total, err := countSQLStatements(sql)
			require.NoError(t, err)
			parts, err := util.SplitSQLQueries(util.StripSQLComments(sql))
			require.NoError(t, err)
			sum := 0
			for _, p := range parts {
				assert.NoError(t, checkSingleStatement(p), "part: %s", p)
				n, err := countSQLStatements(p)
				require.NoError(t, err)
				sum += n
			}
			assert.Equal(t, total, sum)
		})
	}
}

func TestCheckStatement(t *testing.T) {
	tests := []struct {
		name    string
		sql     string
		wantErr error
	}{
		{"single select", "SELECT 1", nil},
		{"semicolon in literals", `SELECT ';', E'\';', $a$;$a$, "x;y" FROM (SELECT 1 AS "x;y")`, nil},
		{"dynamic pivot", "PIVOT (SELECT 'a' AS k, 1 AS v) ON k USING sum(v)", nil},
		{"dynamic pivot with semicolon in literal", "PIVOT (SELECT 'a;b' AS k, 1 AS v) ON k USING sum(v)", nil},
		// Inputs a buggy splitter could produce: DuckDB would run all statements.
		{"hidden second statement", "SELECT 1; CREATE TABLE t (a INT)", errMultipleStatements},
		{"hidden statement after pivot", "PIVOT (SELECT 'a' AS k, 1 AS v) ON k USING sum(v); CREATE TABLE t (a INT)", errMultipleStatements},
		{"hidden statement via E-string", `SELECT E'\'x'; CREATE TABLE t (a INT); SELECT E'\'x'`, errMultipleStatements},
		{"disallowed statement", "CREATE TABLE t (a INT)", errDisallowedStatement},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckStatement(nil, tt.sql)
			if tt.wantErr == nil {
				assert.NoError(t, err)
			} else {
				assert.True(t, errors.Is(err, tt.wantErr), "got %v", err)
			}
		})
	}

	err := CheckStatement(nil, "SELEC 1")
	assert.ErrorContains(t, err, "Parser Error")
}

func TestContainsDisallowedFunctionStringLiterals(t *testing.T) {
	tests := []struct {
		name     string
		sql      string
		expected bool
	}{
		{"call after dollar string with quote", "SELECT $x$'$x$, error('a'), 'b'", true},
		{"call after quoted identifier with quote", `SELECT 1 AS "it's", error('a'), 'b'`, true},
		{"call after dollar string with comment marker", "SELECT $x$ -- $x$, error('a')", true},
		{"call after E-string", `SELECT E'\'', error('a'), '\'`, true},
		{"quoted function name", `SELECT "error"('a')`, true},
		{"name inside dollar string", "SELECT $x$ error('a') $x$", false},
		{"name inside E-string", `SELECT E'\' error(' '`, false},
		{"name inside comment", "SELECT 1 /* error('a') */", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, containsDisallowedFunction(tt.sql), "SQL: %s", tt.sql)
		})
	}
}
