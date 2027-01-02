// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"shaper/server/util"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsAllowedStatement(t *testing.T) {
	tests := []struct {
		name     string
		sql      string
		expected bool
	}{
		// Basic Allowed
		{"Select", "SELECT * FROM users", true},
		{"Summarize", "SUMMARIZE SELECT 1", true},
		{"Describe", "DESCRIBE users", true},
		{"Show Tables", "SHOW TABLES", true},
		{"Show All Tables", "SHOW ALL TABLES", true},
		{"Explain", "EXPLAIN SELECT 1", true},
		{"Explain Analyze", "EXPLAIN ANALYZE SELECT 1", true},
		{"Pivot", "PIVOT sales ON region USING SUM(amount)", true},
		{"Unpivot", "UNPIVOT sales ON jan, feb INTO NAME month VALUE amount", true},

		// Basic Disallowed
		{"Drop Table", "DROP TABLE users", false},
		{"Delete", "DELETE FROM users", false},
		{"Insert", "INSERT INTO users VALUES (1)", false},
		{"Update", "UPDATE users SET name = 'foo'", false},
		{"Create Table", "CREATE TABLE users (id INT)", false},
		{"Alter Table", "ALTER TABLE users ADD COLUMN name TEXT", false},

		// Side Effects (Allowed)
		{"Set", "SET VARIABLE x = 1", true},
		{"Attach", "ATTACH 'file.db' AS other", false},
		{"Use", "USE other", true},
		{"Create Temp Table", "CREATE TEMPORARY TABLE foo AS SELECT 1", true},
		{"Begin", "BEGIN TRANSACTION", true},
		{"Commit", "COMMIT", true},

		// WITH Statements
		{"With Select", "WITH t AS (SELECT 1) SELECT * FROM t", true},
		{"With Recursive", "WITH RECURSIVE t AS (SELECT 1) SELECT * FROM t", true},
		{"With Multiple CTEs", "WITH t1 AS (SELECT 1), t2 AS (SELECT 2) SELECT * FROM t1, t2", true},
		{"With Disallowed in CTE", "WITH t AS (DROP TABLE x) SELECT 1", false},
		{"With Disallowed in Main", "WITH t AS (SELECT 1) DROP TABLE x", false},
		{"With CTE Column List", "WITH t(a, b) AS (SELECT 1, 2) SELECT * FROM t", true},
		{"With Quoted CTE", "WITH \"my table\" AS (SELECT 1) SELECT * FROM \"my table\"", true},

		// Nested Queries
		{"Parenthesized Select", "(SELECT 1)", true},
		{"Union", "(SELECT 1) UNION SELECT 2", true},
		{"Union All", "(SELECT 1) UNION ALL SELECT 2", true},
		{"Nested Union", "((SELECT 1) UNION (SELECT 2))", true},
		{"Union with Disallowed", "(SELECT 1) UNION (DROP TABLE x)", false},
		{"Disallowed in Parens", "(DROP TABLE x)", false},

		// Explain cases
		// Incomplete statements fail DuckDB's parser and are rejected before
		// the allow-list is consulted.
		{"Explain only", "EXPLAIN", false},
		{"Explain Analyze only", "EXPLAIN ANALYZE", false},
		{"Explain Disallowed", "EXPLAIN DROP TABLE x", false},
		{"Explain Analyze Disallowed", "EXPLAIN ANALYZE DROP TABLE x", false},

		// Block comments in parenthesized queries
		{"Parens with block comment containing quote", "(SELECT /* ' */ 1)", true},
		{"Parens with block comment containing paren", "(SELECT /* ) */ 1)", true},

		// Remote database functions: DML and connection management (blocked)
		{"Postgres Execute", "SELECT * FROM postgres_execute('catalog', 'INSERT INTO t VALUES(1)')", false},
		{"Postgres Attach Func", "SELECT * FROM postgres_attach('dsn')", false},
		{"Postgres Configure Pool", "SELECT * FROM postgres_configure_pool('catalog', 4)", false},
		{"MySQL Execute", "SELECT * FROM mysql_execute('catalog', 'INSERT INTO t VALUES(1)')", false},
		{"MySQL Attach Func", "SELECT * FROM mysql_attach('dsn')", false},
		{"SQLite Attach Func", "SELECT * FROM sqlite_attach('file.db')", false},
		{"Postgres Execute Case Insensitive", "SELECT * FROM POSTGRES_EXECUTE('catalog', 'DELETE FROM t')", false},
		{"Postgres Execute In CTE", "WITH t AS (SELECT * FROM postgres_execute('c', 'INSERT INTO t VALUES(1)')) SELECT * FROM t", false},
		{"Postgres Execute Quoted", `SELECT * FROM "postgres_execute"('catalog', 'INSERT INTO t VALUES(1)')`, false},
		{"Not A Function Name", "SELECT my_postgres_execute FROM t", true},
		{"Function Name In String", "SELECT 'postgres_execute' AS label", true},

		// Disallowed functions in comments (should be allowed - comments are not code)
		{"Error In Line Comment", "SELECT * FROM logs -- handle error(s)", true},
		{"Error In Block Comment", "SELECT /* error() handling */ 1", true},
		{"Postgres Execute In Comment", "SELECT 1 -- postgres_execute('c', 'x')", true},
		{"Error In Nested Block Comment", "SELECT /* outer /* error() */ */ 1", true},
		{"Actual Error Not In Comment", "SELECT error('fail')", false},

		// E-string backslash escapes (should not false-positive)
		{"Error In E-string", `SELECT E'can\'t call error(handler)' AS msg`, true},
		{"Error After E-string", `SELECT E'safe\'' || error('x')`, false},

		// Remote database functions: arbitrary SQL & unattached connections (blocked)
		{"Postgres Query", "SELECT * FROM postgres_query('catalog', 'SELECT 1')", false},
		{"Postgres Scan", "SELECT * FROM postgres_scan('connstr', 'schema', 'table')", false},
		{"Postgres Scan Pushdown", "SELECT * FROM postgres_scan_pushdown('connstr', 'schema', 'table')", false},
		{"MySQL Query", "SELECT * FROM mysql_query('catalog', 'SELECT 1')", true},

		// Remote database functions: non-postgres scan/pushdown
		{"MySQL Scan", "SELECT * FROM mysql_scan('catalog', 'schema', 'table')", true},
		{"MySQL Scan Pushdown", "SELECT * FROM mysql_scan_pushdown('catalog', 'schema', 'table')", true},
		{"SQLite Scan", "SELECT * FROM sqlite_scan('file.db', 'table')", true},

		// Dynamic SQL execution functions (blocked — could invoke any disallowed function)
		{"DuckDB Query Function", "SELECT * FROM query('SELECT 1')", false},
		{"DuckDB Query Function Quoted", `SELECT * FROM "query"('SELECT 1')`, false},
		{"DuckDB Query Function Case Insensitive", "SELECT * FROM QUERY('SELECT 1')", false},
		{"DuckDB Query Function In String", "SELECT 'query(1)' AS label", true},
		{"DuckDB Query Table Function Allowed", "SELECT * FROM query_table('users')", true},
		{"Not Query Function", "SELECT my_query(1) FROM t", true},
		{"JSON Execute Serialized SQL", "SELECT * FROM json_execute_serialized_sql('{}')", false},

		// Global logging, profiling, parser, encryption-key, and checkpoint side-effect functions (blocked)
		{"Enable Logging", "CALL enable_logging(storage='file', storage_config={'path': '/tmp/x'})", false},
		{"Disable Logging", "CALL disable_logging()", false},
		{"Truncate DuckDB Logs", "CALL truncate_duckdb_logs()", false},
		{"Enable Profiling", "CALL enable_profiling(format='json', save_location='/tmp/p.json')", false},
		{"Disable Profiling", "CALL disable_profiling()", false},
		{"Enable PEG Parser", "CALL enable_peg_parser()", false},
		{"Disable PEG Parser", "CALL disable_peg_parser()", false},
		{"Add Parquet Key", "CALL add_parquet_key('k1', '0123456789112345')", false},
		{"Checkpoint", "CALL checkpoint()", false},
		{"Force Checkpoint", "CALL force_checkpoint()", false},

		// Line comment inside WITH CTE must not bypass allow-list via findClosingParen
		{"With CTE Line Comment Delete Bypass", "WITH t AS (\nSELECT 1 -- ) SELECT 1\n) DELETE FROM users", false},
		{"With CTE CR Line Comment Insert Bypass", "WITH t AS (\rSELECT 1 -- ) SELECT 1\r) INSERT INTO users VALUES (1)", false},

		// set_config blocked (prevents overriding PostgreSQL session variables)
		{"Set Config Direct", "SELECT set_config('shaper.tenant_id', 'evil', true)", false},
		{"Set Config In Subquery", "SELECT * FROM (SELECT set_config('x', 'y', true))", false},
		{"Set Config Case Insensitive", "SELECT SET_CONFIG('x', 'y', true)", false},
		{"Set Config In String", "SELECT 'set_config is a function' AS label", true},
		{"Set Config In Comment", "SELECT 1 -- set_config('x', 'y', true)", true},

		// Parser desync bypass regression tests
		{"Dollar-Quote Desync Postgres Execute", `SELECT $$'$$ AS a, postgres_execute($$pgdb$$, $$SET LOCAL shaper.tenant_id = 'evil'$$) AS b, $$'$$ AS c`, false},
		{"Dollar-Quote Desync Tagged", `SELECT $tag$'$tag$ AS a, set_config($$shaper.tenant_id$$, $$evil$$, true) AS b, $tag$'$tag$ AS c`, false},
		{"Dollar-Quote Desync Error", `SELECT $$'$$ AS a, error($$leaked$$) AS b, $$'$$ AS c`, false},
		{"Function Name Inside Dollar-Quote Allowed", `SELECT $$postgres_execute('pgdb', 'x')$$ AS label`, true},
		{"Double-Quote Identifier Single-Quote Desync", `SELECT 1 AS "'", error(chr(80)), 1 AS "'"`, false},
		{"Double-Quote Identifier Postgres Execute Desync", `SELECT 1 AS "'", * FROM postgres_execute($$pgdb$$, $$x$$), (SELECT 1 AS "'")`, false},
		{"Adjacent Block Comment Before Disallowed Function", `SELECT /* */postgres_execute('catalog', 'x')`, false},
		{"Identifier Ending With E Before Single Quote Desync", `SELECT CASE'abc\' || error('x') || ''`, false},
		{"Form-Feed Whitespace Before Disallowed Function", "SELECT error\f('boom')", false},
		{"Form-Feed Whitespace Before Query Function", "SELECT * FROM query\f('SELECT 1')", false},
		{"Form-Feed Whitespace After Quoted Disallowed Function", "SELECT * FROM \"postgres_execute\"\f('pgdb', 'x')", false},

		// Edge Cases
		{"Leading Spaces", "   SELECT 1", true},
		{"Newlines", "\nSELECT\n1", true},
		{"Semicolon", "SELECT 1;", true},
		{"Quoted keywords in identifiers", "SELECT \"DROP\" FROM t", true},
		{"False match for keyword prefix", "SETTINGS", false},
		{"Empty string", "", true},
		{"Space string", "   ", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsAllowedStatement(nil, tt.sql), "SQL: %s", tt.sql)
		})
	}
}

func TestIsTransactionControlStatement(t *testing.T) {
	assert.True(t, isTransactionControlStatement("BEGIN"))
	assert.True(t, isTransactionControlStatement("  begin transaction;"))
	assert.True(t, isTransactionControlStatement("BEGIN READ ONLY"))
	assert.True(t, isTransactionControlStatement("COMMIT"))
	assert.True(t, isTransactionControlStatement("ROLLBACK;"))
	assert.True(t, isTransactionControlStatement("ABORT"))
	assert.True(t, isTransactionControlStatement("EXPLAIN COMMIT"))
	assert.True(t, isTransactionControlStatement("EXPLAIN ANALYZE COMMIT;"))
	assert.True(t, isTransactionControlStatement("EXPLAIN ANALYZE ROLLBACK"))
	assert.True(t, isTransactionControlStatement("EXPLAIN ANALYZE BEGIN"))
	assert.True(t, isTransactionControlStatement("(COMMIT)"))
	assert.True(t, isTransactionControlStatement("((ROLLBACK))"))
	assert.True(t, isTransactionControlStatement("WITH t AS (SELECT 1) COMMIT"))
	assert.False(t, isTransactionControlStatement("SELECT 1"))
	assert.False(t, isTransactionControlStatement("EXPLAIN SELECT 1"))
	assert.False(t, isTransactionControlStatement("EXPLAIN ANALYZE SELECT 1"))
	assert.False(t, isTransactionControlStatement("SET VARIABLE x = 'commit'"))
}

func TestIsAllowedTaskStatement(t *testing.T) {
	tests := []struct {
		name     string
		sql      string
		expected bool
	}{
		// Basic Allowed
		{"Select", "SELECT * FROM users", true},
		{"Insert", "INSERT INTO users VALUES (1)", true},
		{"Update", "UPDATE users SET name = 'foo'", true},
		{"Delete", "DELETE FROM users", true},
		{"Create Table", "CREATE TABLE users (id INT)", true},
		{"Drop Table", "DROP TABLE users", true},

		{"Install", "INSTALL httpfs", true},
		{"Load", "LOAD httpfs", true},
		{"Set Config", "SET threads = 4", false},
		{"Reset Config", "RESET threads", false},
		{"Attach", "ATTACH 'file.db' AS other", true},
		{"Detach", "DETACH other", true},
		{"Create Secret", "CREATE SECRET (TYPE S3)", true},
		{"Pragma", "PRAGMA threads=4", false},

		// Allowed Side Effects
		{"Set Variable", "SET VARIABLE x = 1", true},
		{"Reset Variable", "RESET VARIABLE x", true},
		{"Begin", "BEGIN TRANSACTION", true},
		{"Commit", "COMMIT", true},

		// WITH Statements
		{"With Select", "WITH t AS (SELECT 1) SELECT * FROM t", true},
		// Syntactically invalid combinations fail DuckDB's parser before allow-list checks.
		{"With Install", "WITH t AS (SELECT 1) INSTALL httpfs", false},
		{"With Disallowed in CTE", "WITH t AS (INSTALL httpfs) SELECT 1", false},

		// Nested Queries
		{"Parenthesized Select", "(SELECT 1)", true},
		{"Union", "(SELECT 1) UNION SELECT 2", true},
		{"Union with Disallowed", "(SELECT 1) UNION (INSTALL httpfs)", false},

		// Multi-statement bypass attempts in tasks
		{"Multi-statement hidden SET", "SELECT 1; SET threads = 4", false},
		{"Multi-statement hidden PRAGMA via E-string", `SELECT E'\'x'; PRAGMA threads=4; SELECT E'\'x'`, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsAllowedTaskStatement(nil, tt.sql), "Regular SQL: %s", tt.sql)
		})
	}

	initTests := []struct {
		name     string
		sql      string
		expected bool
	}{
		{"Attach", "ATTACH 'file.db' AS other", true},
		{"Detach", "DETACH other", true},
		{"Create Secret", "CREATE SECRET (TYPE S3)", true},
		{"Set Config", "SET threads = 4", false}, // Now false everywhere
		{"Reset Config", "RESET threads", false}, // Now false everywhere
		{"Install", "INSTALL httpfs", true},      // Now true everywhere
	}

	for _, tt := range initTests {
		t.Run("Init/"+tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, IsAllowedTaskStatement(nil, tt.sql), "Init SQL: %s", tt.sql)
		})
	}
}

func TestExtensionRestrictions(t *testing.T) {
	appNoCommunity := &App{
		NoDuckDBCommunityExtensions: true,
	}

	assert.NoError(t, ValidateTaskStatement(appNoCommunity, "INSTALL httpfs"))
	assert.NoError(t, ValidateTaskStatement(appNoCommunity, "INSTALL 'httpfs'"))
	assert.NoError(t, ValidateTaskStatement(appNoCommunity, "INSTALL httpfs FROM core"))
	assert.NoError(t, ValidateTaskStatement(appNoCommunity, "LOAD httpfs"))
	assert.Error(t, ValidateTaskStatement(appNoCommunity, "INSTALL spatial FROM community"))
	assert.Error(t, ValidateTaskStatement(appNoCommunity, "INSTALL 'spatial' FROM 'community'"))
	assert.Error(t, ValidateTaskStatement(appNoCommunity, "INSTALL \"spatial\" FROM community;"))
	assert.Error(t, ValidateTaskStatement(appNoCommunity, "FORCE INSTALL spatial FROM community"))

	appAllowed := &App{
		AllowedDuckDBExtensions: []string{"httpfs", "parquet"},
	}

	assert.NoError(t, ValidateTaskStatement(appAllowed, "INSTALL httpfs"))
	assert.NoError(t, ValidateTaskStatement(appAllowed, "INSTALL 'httpfs'"))
	assert.NoError(t, ValidateTaskStatement(appAllowed, "INSTALL \"httpfs\""))
	assert.NoError(t, ValidateTaskStatement(appAllowed, "LOAD httpfs"))
	assert.NoError(t, ValidateTaskStatement(appAllowed, "LOAD 'httpfs'"))
	assert.NoError(t, ValidateTaskStatement(appAllowed, "FORCE INSTALL httpfs"))
	assert.NoError(t, ValidateTaskStatement(appAllowed, "INSTALL json")) // builtin
	assert.NoError(t, ValidateTaskStatement(appAllowed, "LOAD parquet")) // allowed + builtin
	assert.NoError(t, ValidateTaskStatement(appAllowed, "INSTALL '/custom/path/httpfs.duckdb_extension'"))

	assert.Error(t, ValidateTaskStatement(appAllowed, "INSTALL spatial"))
	assert.Error(t, ValidateTaskStatement(appAllowed, "INSTALL 'spatial'"))
	assert.Error(t, ValidateTaskStatement(appAllowed, "LOAD spatial"))
	assert.Error(t, ValidateTaskStatement(appAllowed, "FORCE INSTALL spatial"))
	assert.Error(t, ValidateTaskStatement(appAllowed, "INSTALL '/custom/path/spatial.duckdb_extension'"))

	// Combined restrictions
	appCombined := &App{
		AllowedDuckDBExtensions:     []string{"httpfs", "spatial"},
		NoDuckDBCommunityExtensions: true,
	}

	assert.NoError(t, ValidateTaskStatement(appCombined, "INSTALL httpfs"))
	assert.Error(t, ValidateTaskStatement(appCombined, "INSTALL spatial FROM community"))
	assert.Error(t, ValidateTaskStatement(appCombined, "INSTALL sqlite_scanner"))

	// Invalid statements
	assert.Error(t, ValidateTaskStatement(appAllowed, "INSTALL;"))
	assert.Error(t, ValidateTaskStatement(appAllowed, "LOAD;"))
}

func TestIsAllowedStatementMemory(t *testing.T) {
	appMemory := &App{DuckDBDSN: ":memory:"}
	appFile := &App{DuckDBDSN: "file.db"}

	// ATTACH is disallowed in dashboards in all modes (including :memory:).
	assert.False(t, IsAllowedStatement(appMemory, "ATTACH 'data.db' AS data"))
	assert.False(t, IsAllowedStatement(appMemory, "ATTACH 'data.sqlite' AS s (TYPE SQLITE)"))
	assert.False(t, IsAllowedStatement(appFile, "ATTACH 'data.db' AS data"))
	assert.False(t, IsAllowedStatement(nil, "ATTACH 'data.db' AS data"))
	assert.False(t, IsAllowedStatement(appMemory, "ATTACH 'postgres://user:pass@localhost/mydb' AS pgdb"))
}

func TestValidateDashboardStatement_PgSessionVarsAndAllowlist(t *testing.T) {
	t.Run("PG read functions blocked when PG session vars enabled", func(t *testing.T) {
		app := &App{NoPgSessionVars: false}
		for _, tc := range []struct {
			fn  string
			sql string
		}{
			{"postgres_query", "SELECT * FROM postgres_query('pgdb', 'SELECT 1')"},
			{"postgres_scan", "SELECT * FROM postgres_scan('dbname=test', 'public', 'users')"},
			{"postgres_scan_pushdown", "SELECT * FROM postgres_scan_pushdown('dbname=test', 'public', 'users')"},
		} {
			err := ValidateDashboardStatement(app, tc.sql)
			assert.Error(t, err, tc.fn)
			assert.Contains(t, err.Error(), tc.fn)
			assert.Contains(t, err.Error(), "--no-pg-session-vars")
		}
	})

	t.Run("PG read functions allowed when --no-pg-session-vars is set, but set_config and query stay blocked", func(t *testing.T) {
		app := &App{NoPgSessionVars: true}
		assert.NoError(t, ValidateDashboardStatement(app, "SELECT * FROM postgres_query('pgdb', 'SELECT 1')"))
		assert.NoError(t, ValidateDashboardStatement(app, "SELECT * FROM postgres_scan('dbname=test', 'public', 'users')"))
		assert.NoError(t, ValidateDashboardStatement(app, "SELECT * FROM postgres_scan_pushdown('dbname=test', 'public', 'users')"))

		err := ValidateDashboardStatement(app, "SELECT set_config('shaper.tenant_id', 'evil', true)")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), `"set_config"`)

		err = ValidateDashboardStatement(app, "SELECT * FROM query('SELECT 1')")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), `"query"`)
		assert.Contains(t, err.Error(), "query_table()")

		assert.Error(t, ValidateDashboardStatement(app, "SELECT * FROM json_execute_serialized_sql('{}')"))
		assert.Error(t, ValidateDashboardStatement(app, "SELECT * FROM postgres_execute('pgdb', 'DELETE FROM t')"))
	})

	t.Run("deprecated --allowed-sql-functions selectively allows listed functions", func(t *testing.T) {
		app := &App{
			NoPgSessionVars:     false,
			AllowedSQLFunctions: []string{"query", " POSTGRES_QUERY ", "set_config"},
		}
		assert.NoError(t, ValidateDashboardStatement(app, "SELECT * FROM query('SELECT 1')"))
		assert.NoError(t, ValidateDashboardStatement(app, "SELECT * FROM postgres_query('pgdb', 'SELECT 1')"))
		assert.NoError(t, ValidateDashboardStatement(app, "SELECT set_config('shaper.tenant_id', 'ok', true)"))

		// Unlisted disallowed functions remain blocked
		assert.Error(t, ValidateDashboardStatement(app, "SELECT * FROM postgres_scan('dbname=test', 'public', 'users')"))
		assert.Error(t, ValidateDashboardStatement(app, "SELECT * FROM postgres_execute('pgdb', 'DELETE FROM t')"))
		assert.Error(t, ValidateDashboardStatement(app, "SELECT error('boom')"))
		assert.Error(t, ValidateDashboardStatement(app, "SELECT * FROM json_execute_serialized_sql('{}')"))
	})

	t.Run("query_table remains allowed by default", func(t *testing.T) {
		assert.NoError(t, ValidateDashboardStatement(&App{}, "SELECT * FROM query_table('users')"))
	})

	t.Run("disallowed statement returns error", func(t *testing.T) {
		err := ValidateDashboardStatement(&App{}, "DROP TABLE users")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not allowed")
	})
}

func TestSplitWithStatement(t *testing.T) {
	tests := []struct {
		name         string
		sql          string
		expectedMain string
		expectedCtes []string
		expectErr    bool
	}{
		{
			"Simple WITH",
			"WITH t AS (SELECT 1) SELECT * FROM t",
			" SELECT * FROM t",
			[]string{"SELECT 1"},
			false,
		},
		{
			"WITH Recursive",
			"WITH RECURSIVE t AS (SELECT 1) SELECT * FROM t",
			" SELECT * FROM t",
			[]string{"SELECT 1"},
			false,
		},
		{
			"Multiple CTEs",
			"WITH t1 AS (SELECT 1), t2 AS (SELECT 2) SELECT * FROM t1",
			" SELECT * FROM t1",
			[]string{"SELECT 1", "SELECT 2"},
			false,
		},
		{
			"CTE with columns",
			"WITH t(a, b) AS (SELECT 1, 2) SELECT * FROM t",
			" SELECT * FROM t",
			[]string{"SELECT 1, 2"},
			false,
		},
		{
			"Quoted CTE name",
			"WITH \"table\" AS (SELECT 1) SELECT * FROM \"table\"",
			" SELECT * FROM \"table\"",
			[]string{"SELECT 1"},
			false,
		},
		{
			"CTE with nested parens",
			"WITH t AS (SELECT (SELECT 1)) SELECT * FROM t",
			" SELECT * FROM t",
			[]string{"SELECT (SELECT 1)"},
			false,
		},
		{
			"CTE with strings containing parens",
			"WITH t AS (SELECT '(parenthesized)') SELECT * FROM t",
			" SELECT * FROM t",
			[]string{"SELECT '(parenthesized)'"},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			main, ctes, err := splitWithStatement(tt.sql)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, strings.TrimSpace(tt.expectedMain), strings.TrimSpace(main))
				assert.Equal(t, tt.expectedCtes, ctes)
			}
		})
	}
}

func TestSQLValidatorUnicodeWhitespaceBypasses(t *testing.T) {
	// All 18 code points rewritten to ASCII space by DuckDB's Parser::StripUnicodeSpaces.
	duckDBUnicodeSpaces := []rune{
		0x00A0,
		0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007, 0x2008, 0x2009, 0x200A, 0x200B,
		0x202F, 0x205F, 0x2060, 0x3000, 0xFEFF,
	}

	app := &App{
		BlockedDuckDBFunctions: []string{"custom_blocked_fn"},
	}

	for _, r := range duckDBUnicodeSpaces {
		us := string(r)

		// Issue 2: Unicode space between denied function name and '(' (unquoted and quoted)
		for _, sql := range []string{
			"SELECT * FROM query" + us + "('SELECT 42 AS x')",
			`SELECT * FROM "query"` + us + `('SELECT 42 AS x')`,
			"SELECT error" + us + "('boom')",
			"SELECT * FROM postgres_query" + us + "('pgdb', 'SELECT 1')",
			"SELECT * FROM enable_logging" + us + "(storage := 'file', storage_path := '/proc/nope/q.log')",
			"SELECT custom_blocked_fn" + us + "(1)",
		} {
			err := ValidateDashboardStatement(app, sql)
			assert.Error(t, err, "expected disallowed function error for U+%04X in %q", r, sql)
		}

		// Issue 4: Unicode space before E'...' escape string or $tag$ dollar-quoted string
		for _, sql := range []string{
			"SELECT " + us + `E'a\' ' , error('QA_MARKER') -- '`,
			"SELECT " + us + `$q$ x $q$ , m FROM query('SELECT 42 AS m') -- $q$`,
			"WITH c AS (SELECT " + us + `E'a\' ) SELECT 1 ' ) INSERT INTO qa_x SELECT 42 RETURNING a -- '`,
			"WITH c AS (SELECT " + us + `E'a\' ) SELECT 1 ' ) UPDATE qa_x SET a = 1 -- '`,
			"WITH c AS (SELECT " + us + `E'a\' ) SELECT 1 ' ) DELETE FROM qa_x -- '`,
		} {
			err := ValidateDashboardStatement(app, sql)
			assert.Error(t, err, "expected rejection for string-span desync U+%04X in %q", r, sql)
		}

		// Task validator must also reject Unicode whitespace bypasses
		assert.Error(t, ValidateTaskStatement(app, "PRAGMA"+us+"version"), "PRAGMA with U+%04X", r)
		assert.Error(t, ValidateTaskStatement(app, us+"PRAGMA version"), "leading U+%04X PRAGMA", r)
		assert.Error(t, ValidateTaskStatement(app, "SET"+us+"threads = 1"), "SET with U+%04X", r)
	}

	// Legitimate string literals containing Unicode spaces must remain allowed
	assert.NoError(t, ValidateDashboardStatement(app, "SELECT 'hello\u00a0world' AS greeting"))

	// Reverse lexer desync: Unicode whitespace NOT stripped by DuckDB (e.g. U+0085, U+1680, U+2028, U+2029)
	// must NOT be normalized to ASCII space, and AST validation must reject any hidden DML or denied call.
	for _, r := range []rune{0x0085, 0x1680, 0x2028, 0x2029} {
		us := string(r)
		assert.False(t, util.IsDuckDBUnicodeSpace(r), "U+%04X is not stripped by DuckDB", r)
		for _, sql := range []string{
			"SELECT " + us + `E'a\' ' , error('QA_MARKER') -- '`,
			"SELECT " + us + `$q$ x $q$ , m FROM query('SELECT 42 AS m') -- $q$`,
		} {
			assert.Error(t, ValidateDashboardStatement(app, sql), "reverse desync U+%04X in %q", r, sql)
		}
	}

	// PIVOT keyword inside string literal / CTE must not bypass AST check for DML
	assert.Error(t, ValidateDashboardStatement(app, "WITH c AS (SELECT 'PIVOT' AS x) INSERT INTO t VALUES (1)"))
	assert.NoError(t, ValidateDashboardStatement(app, "PIVOT (SELECT 'a' AS k, 1 AS v) ON k USING SUM(v)"))
	assert.NoError(t, ValidateDashboardStatement(app, "WITH c AS (SELECT 'a' AS k, 1 AS v) PIVOT c ON k USING SUM(v)"))

	// Task validator: multi-space FORCE INSTALL and EXPLAIN [ANALYZE] wrapping disallowed statements
	restrictedExtApp := &App{AllowedDuckDBExtensions: []string{"postgres"}}
	assert.Error(t, ValidateTaskStatement(restrictedExtApp, "FORCE  INSTALL httpfs"))
	assert.Error(t, ValidateTaskStatement(restrictedExtApp, "FORCE\tINSTALL httpfs"))
	assert.Error(t, ValidateTaskStatement(restrictedExtApp, "EXPLAIN ANALYZE FORCE  INSTALL httpfs"))
	assert.Error(t, ValidateTaskStatement(app, "EXPLAIN PRAGMA version"))
	assert.Error(t, ValidateTaskStatement(app, "EXPLAIN ANALYZE SET threads = 1"))
}

func TestPostgresStateSchemaIsolationHardening(t *testing.T) {
	pgMemApp := &App{
		StateBackend:   StateBackendPostgres,
		PostgresSchema: "shaper",
		DuckDBDSN:      ":memory:",
	}
	pgRemoteApp := &App{
		StateBackend:   StateBackendPostgres,
		PostgresSchema: "shaper",
		DuckDBDSN:      "md:analytics_db",
	}
	pgNoSessionVarsApp := &App{
		StateBackend:    StateBackendPostgres,
		PostgresSchema:  "shaper",
		NoPgSessionVars: true,
	}

	// 1. Disallowed Postgres functions blocked in tasks across BOTH memory and remote DuckDB modes.
	for _, fnSQL := range []string{
		"SELECT * FROM postgres_query('pgdb', 'SELECT * FROM shaper.kv_store')",
		"SELECT * FROM postgres_scan('dbname=x', 'shaper', 'kv_store')",
		"SELECT * FROM postgres_scan_pushdown('dbname=x', 'shaper', 'kv_store')",
		"CALL postgres_execute('pgdb', 'DELETE FROM shaper.users')",
		"CALL postgres_attach('dbname=x')",
		"CALL mysql_attach('dbname=x')",
	} {
		assert.Error(t, ValidateTaskStatement(pgMemApp, fnSQL), "expected memory Postgres task rejection for %q", fnSQL)
		assert.Error(t, ValidateTaskStatement(pgRemoteApp, fnSQL), "expected remote-DuckDB Postgres task rejection for %q", fnSQL)
	}

	// 2. Dashboard validation blocks postgres_query/scan in Postgres mode even with --no-pg-session-vars.
	for _, dashSQL := range []string{
		"SELECT * FROM postgres_query('pgdb', 'SELECT * FROM shaper.kv_store')",
		"SELECT * FROM postgres_scan('dbname=x', 'shaper', 'kv_store')",
		"SELECT * FROM postgres_scan_pushdown('dbname=x', 'shaper', 'kv_store')",
	} {
		assert.Error(t, ValidateDashboardStatement(pgNoSessionVarsApp, dashSQL), "expected dashboard rejection for %q", dashSQL)
	}

	// 3. ATTACH hardening for Postgres: must specify AS alias and must not pin protected schema.
	localCats := map[string]bool{"memory": true, "temp": true, "system": true}
	_, _, err := validateTaskAttachForPostgres("ATTACH 'dbname=app' (TYPE postgres)", localCats, "shaper")
	assert.Error(t, err, "Postgres ATTACH without AS alias must be rejected")

	_, _, err = validateTaskAttachForPostgres("ATTACH 'dbname=app' AS pgdb (TYPE postgres, SCHEMA 'shaper')", localCats, "shaper")
	assert.Error(t, err, "Postgres ATTACH with SCHEMA pointing to protected state schema must be rejected")

	_, _, err = validateTaskAttachForPostgres("ATTACH 'dbname=app options=-c%20search_path=shaper' AS pgdb (TYPE postgres)", localCats, "shaper")
	assert.Error(t, err, "Postgres ATTACH with search_path DSN pointing to protected state schema must be rejected")

	alias, attachType, err := validateTaskAttachForPostgres("ATTACH 'dbname=app' AS pgdb (TYPE postgres, SCHEMA 'analytics')", localCats, "shaper")
	assert.NoError(t, err)
	assert.Equal(t, "pgdb", alias)
	assert.Equal(t, "postgres", attachType)

	// 4. checkPostgresStateSchemaAccess blocks query_table, COPY FROM DATABASE, 3-part and 2-part state schema access.
	pgCats := map[string]bool{"pgdb": true}
	for _, blocked := range []string{
		"SELECT * FROM pgdb.shaper.kv_store",
		`SELECT * FROM "pgdb"."SHAPER"."users"`,
		"USE pgdb; SELECT * FROM shaper.kv_store",
		`SELECT * FROM "shaper".api_keys`,
		"SELECT * FROM query_table('pgdb.shaper.kv_store')",
		"COPY FROM DATABASE pgdb TO temp",
		"EXPLAIN COPY FROM DATABASE pgdb TO temp",
	} {
		assert.Error(t, checkPostgresStateSchemaAccess(pgMemApp, context.Background(), blocked, pgCats), "expected state schema protection for %q", blocked)
	}

	// Legitimate non-state-schema queries remain allowed.
	for _, allowed := range []string{
		"SELECT * FROM pgdb.analytics.orders",
		"SELECT u.id FROM analytics.users u",
		"SELECT 'shaper.kv_store' AS label",
	} {
		assert.NoError(t, checkPostgresStateSchemaAccess(pgMemApp, context.Background(), allowed, pgCats), "expected allowed query %q", allowed)
	}
}
