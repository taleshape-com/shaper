// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupValidateTestApp(t *testing.T) (*App, string) {
	t.Helper()
	db, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	for _, ct := range dbTypes {
		require.NoError(t, createType(db, ct.Name, ct.Definition))
	}

	secretVal := "TOP_SECRET_ALICE_SSN_999887777"
	_, err = db.Exec(`
		CREATE TABLE secrets (
			id INT,
			secret VARCHAR,
			bad_json VARCHAR,
			big_num BIGINT
		);
		INSERT INTO secrets VALUES (1, ?, '{not valid json secret: ' || ?, 987654321098);
	`, secretVal, secretVal)
	require.NoError(t, err)

	return &App{DuckDB: db}, secretVal
}

func TestValidateDashboard_LeakPrevention(t *testing.T) {
	app, secretVal := setupValidateTestApp(t)
	ctx := context.Background()
	redactedOpts := ValidateOptions{RedactDataErrors: true}

	t.Run("error() function is blocked while string literal containing error( is allowed", func(t *testing.T) {
		err := ValidateDashboard(app, ctx, "SELECT error(secret) FROM secrets;", redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Disallowed SQL statement")
		assert.NotContains(t, err.Error(), secretVal)

		// String literal mentioning "error(" must not false-positive
		err = ValidateDashboard(app, ctx, "SELECT 'some error(1)' AS msg;", redactedOpts)
		assert.NoError(t, err)
	})

	t.Run("runtime CAST conversion error preserves target type and never leaks cell value", func(t *testing.T) {
		err := ValidateDashboard(app, ctx, "SELECT CAST(secret AS INT) FROM secrets;", redactedOpts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secretVal)
		assert.Contains(t, err.Error(), "Conversion Error")
		assert.Contains(t, err.Error(), "<redacted>")
		assert.Contains(t, err.Error(), "INT")
	})

	t.Run("runtime JSON and date parse errors never leak cell values", func(t *testing.T) {
		for _, sqlStr := range []string{
			"SELECT json(bad_json) FROM secrets;",
			"SELECT strptime(secret, '%Y-%m-%d') FROM secrets;",
		} {
			err := ValidateDashboard(app, ctx, sqlStr, redactedOpts)
			require.Error(t, err, "sql=%s", sqlStr)
			assert.NotContains(t, err.Error(), secretVal, "leaked secret in %q", err.Error())
			assert.Contains(t, err.Error(), "Invalid Input Error")
		}
	})

	t.Run("runtime numeric out-of-range error never leaks value", func(t *testing.T) {
		err := ValidateDashboard(app, ctx, "SELECT CAST(big_num AS TINYINT) FROM secrets;", redactedOpts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "987654321098")
		assert.Contains(t, err.Error(), "Conversion Error")
	})

	t.Run("dropdown variable from query 1 does not leak into syntax or binder errors in query 2", func(t *testing.T) {
		dashboardSQL := `
			SELECT secret::DROPDOWN AS my_filter FROM secrets;
			SELECT nonexistent_col FROM secrets WHERE secret = getvariable('my_filter');
		`
		err := ValidateDashboard(app, ctx, dashboardSQL, redactedOpts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secretVal)
		assert.Contains(t, err.Error(), "nonexistent_col")
	})

	t.Run("CREATE TEMP TABLE and SET VARIABLE work and redact runtime errors", func(t *testing.T) {
		validSQL := `
			CREATE TEMP TABLE tmp_ids AS SELECT id FROM secrets;
			SET VARIABLE top_id = (SELECT max(id) FROM tmp_ids);
			SELECT getvariable('top_id') AS top_id;
		`
		assert.NoError(t, ValidateDashboard(app, ctx, validSQL, redactedOpts))

		// Compile-time error inside CREATE TEMP TABLE still gives helpful Catalog Error
		badCatalogSQL := `CREATE TEMP TABLE tmp_bad AS SELECT * FROM missing_table_xyz;`
		err := ValidateDashboard(app, ctx, badCatalogSQL, redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing_table_xyz")

		// Runtime error inside CREATE TEMP TABLE redacts secret
		badRuntimeSQL := `CREATE TEMP TABLE tmp_cast AS SELECT CAST(secret AS INT) AS x FROM secrets;`
		err = ValidateDashboard(app, ctx, badRuntimeSQL, redactedOpts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secretVal)
		assert.Contains(t, err.Error(), "Conversion Error")

		// Runtime error inside SET VARIABLE redacts secret
		badVarSQL := `SET VARIABLE v = (SELECT CAST(secret AS INT) FROM secrets LIMIT 1);`
		err = ValidateDashboard(app, ctx, badVarSQL, redactedOpts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secretVal)
	})

	t.Run("dynamic PIVOT works when valid and never leaks pivoted values in binder errors", func(t *testing.T) {
		// Valid dynamic PIVOT succeeds
		assert.NoError(t, ValidateDashboard(app, ctx, "PIVOT secrets ON secret USING count(*);", redactedOpts))

		// Outer query referencing a missing column must NOT leak Candidate bindings
		err := ValidateDashboard(app, ctx, "SELECT typo_col FROM (PIVOT secrets ON secret USING count(*));", redactedOpts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secretVal)
		assert.NotContains(t, strings.ToLower(err.Error()), "candidate bindings:")
		assert.Contains(t, err.Error(), "typo_col")

		// Syntax error in PIVOT still returns full Parser Error
		err = ValidateDashboard(app, ctx, "PIVOT secrets ONN secret USING count(*);", redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Parser Error")
		assert.NotContains(t, err.Error(), secretVal)

		// Temp table created from dynamic PIVOT taints downstream queries in the same dashboard
		tempPivotSQL := `
			CREATE OR REPLACE TEMP TABLE pivoted AS (PIVOT secrets ON secret USING count(*));
			SELECT wrong_col_name FROM pivoted;
		`
		err = ValidateDashboard(app, ctx, tempPivotSQL, redactedOpts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secretVal)
		assert.NotContains(t, strings.ToLower(err.Error()), "candidate bindings:")
		assert.Contains(t, err.Error(), "wrong_col_name")
	})

	t.Run("normal pre-execution Parser, Catalog, and Binder errors remain fully helpful", func(t *testing.T) {
		err := ValidateDashboard(app, ctx, "SELECT FROM WHERE;", redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Parser Error")

		err = ValidateDashboard(app, ctx, "SELECT * FROM no_such_table;", redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Catalog Error")
		assert.Contains(t, err.Error(), "no_such_table")

		err = ValidateDashboard(app, ctx, "SELECT no_such_col FROM secrets;", redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Binder Error")
		assert.Contains(t, err.Error(), "no_such_col")
	})

	t.Run("compile-time type-level casts to Shaper UNION types remain helpful without leaking values", func(t *testing.T) {
		err := ValidateDashboard(app, ctx, "SELECT '10s'::RELOAD;", redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Type VARCHAR can't be cast as UNION")
		assert.Contains(t, err.Error(), "INTERVAL")
		assert.NotContains(t, err.Error(), "TRY_CAST")

		err = ValidateDashboard(app, ctx, "SELECT secret::RELOAD FROM secrets;", redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Type VARCHAR can't be cast as UNION")
		assert.NotContains(t, err.Error(), secretVal)

		err = ValidateDashboard(app, ctx, "SELECT 123::DATEPICKER;", redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Type INTEGER can't be cast as UNION")
		assert.Contains(t, err.Error(), "DATE")

		// Dropdown variable cast to incompatible UNION type stays helpful without leaking value
		dropdownUnionSQL := `
			SELECT secret::DROPDOWN AS my_filter FROM secrets;
			SELECT getvariable('my_filter')::RELOAD;
		`
		err = ValidateDashboard(app, ctx, dropdownUnionSQL, redactedOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Type VARCHAR can't be cast as UNION")
		assert.NotContains(t, err.Error(), secretVal)

		// Constant-folded variable conversion error in Phase 1 must still be redacted
		dropdownCastSQL := `
			SELECT secret::DROPDOWN AS my_filter FROM secrets;
			SELECT CAST(getvariable('my_filter') AS INT);
		`
		err = ValidateDashboard(app, ctx, dropdownCastSQL, redactedOpts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secretVal)
		assert.Contains(t, err.Error(), "Conversion Error")

		// PIVOT-derived struct cast must not leak pivoted column names in STRUCT type
		pivotCastSQL := `SELECT p::RELOAD FROM (PIVOT secrets ON secret USING count(*)) AS p;`
		err = ValidateDashboard(app, ctx, pivotCastSQL, redactedOpts)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secretVal)
		assert.Contains(t, err.Error(), "PIVOT")
	})

	t.Run("StaticOnly mode catches bind errors without executing runtime row casts", func(t *testing.T) {
		staticOpts := ValidateOptions{RedactDataErrors: true, StaticOnly: true}

		// Bad cast on real row does NOT fail in StaticOnly mode (rows never scanned)
		assert.NoError(t, ValidateDashboard(app, ctx, "SELECT CAST(secret AS INT) FROM secrets;", staticOpts))

		// Missing column is still caught in StaticOnly mode
		err := ValidateDashboard(app, ctx, "SELECT missing_col FROM secrets;", staticOpts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing_col")
	})

	t.Run("Shaper post-query value-bearing errors are sanitized fail-closed", func(t *testing.T) {
		sanitized := sanitizePostQueryError(assert.AnError, "", false)
		assert.Contains(t, sanitized.Error(), "details redacted")

		leakingErr := sanitizePostQueryError(
			&testSimpleErr{"invalid union value for dropdown value, got: " + secretVal + " (type string, row, 0, column 0)"},
			"",
			false,
		)
		assert.NotContains(t, leakingErr.Error(), secretVal)
		assert.Contains(t, leakingErr.Error(), "invalid union value for dropdown value (value redacted)")
	})

	t.Run("variable-derived catalog and binder errors never leak secrets", func(t *testing.T) {
		// Insert secrets containing quotes, newlines, and "does not exist" to test regex edge cases.
		trickySecret := "TRICKY\"SECRET\ndoes not exist TAIL_SECRET_777"
		_, err := app.DuckDB.Exec(`CREATE TABLE tricky_secrets (v VARCHAR); INSERT INTO tricky_secrets VALUES (?);`, trickySecret)
		require.NoError(t, err)

		leakPayloads := []struct {
			name       string
			staticOnly bool
			sql        string
		}{
			{
				name: "query_table with variable",
				sql: `
					SET VARIABLE x = (SELECT secret FROM secrets LIMIT 1);
					SELECT * FROM query_table(getvariable('x'));
				`,
			},
			{
				name:       "query_table with variable in StaticOnly mode",
				staticOnly: true,
				sql: `
					SET VARIABLE x = (SELECT secret FROM secrets LIMIT 1);
					SELECT * FROM query_table(getvariable('x'));
				`,
			},
			{
				name: "current_setting with variable",
				sql: `
					SET VARIABLE x = (SELECT secret FROM secrets LIMIT 1);
					SELECT current_setting(getvariable('x'));
				`,
			},
			{
				name: "current_setting with embedded double quote",
				sql: `
					SET VARIABLE x = (SELECT v FROM tricky_secrets LIMIT 1);
					SELECT current_setting(getvariable('x'));
				`,
			},
			{
				name: "pragma_table_info with variable",
				sql: `
					SET VARIABLE x = (SELECT secret FROM secrets LIMIT 1);
					SELECT * FROM pragma_table_info(getvariable('x'));
				`,
			},
			{
				name: "query_table with quote triggering dynamic QualifiedName Parser Error",
				sql: `
					SET VARIABLE x = (SELECT secret FROM secrets LIMIT 1);
					SELECT * FROM query_table('"' || getvariable('x'));
				`,
			},
			{
				name: "pragma_table_info with tricky secret containing does not exist and newline",
				sql: `
					SET VARIABLE x = (SELECT v FROM tricky_secrets LIMIT 1);
					SELECT * FROM pragma_table_info(getvariable('x'));
				`,
			},
			{
				name: "pragma_storage_info with variable",
				sql: `
					SET VARIABLE x = (SELECT secret FROM secrets LIMIT 1);
					SELECT * FROM pragma_storage_info(getvariable('x'));
				`,
			},
			{
				name: "pragma_metadata_info with variable",
				sql: `
					SET VARIABLE x = (SELECT secret FROM secrets LIMIT 1);
					SELECT * FROM pragma_metadata_info(getvariable('x'));
				`,
			},
			{
				name: "pragma_metadata_info with embedded double quote",
				sql: `
					SET VARIABLE x = (SELECT v FROM tricky_secrets LIMIT 1);
					SELECT * FROM pragma_metadata_info(getvariable('x'));
				`,
			},
			{
				name: "non-preparable CALL Phase 2 error fails closed",
				sql: `
					SET VARIABLE x = (SELECT secret FROM secrets LIMIT 1);
					CALL pragma_table_info(getvariable('x'));
				`,
			},
			{
				name: "non-preparable CREATE TEMP MACRO Phase 2 error fails closed",
				sql: `
					SET VARIABLE x = (SELECT secret FROM secrets LIMIT 1);
					CREATE TEMP MACRO leak_macro() AS (SELECT current_setting(getvariable('x')));
				`,
			},
			{
				name: "PIVOT struct CAST unimplemented type error never leaks pivoted column names",
				sql:  `SELECT CAST(r AS INT) FROM (PIVOT (SELECT secret AS k, 1 AS v FROM secrets) ON k USING sum(v)) AS r;`,
			},
			{
				name: "PIVOT union_value unsupported type error never leaks pivoted column names",
				sql:  `SELECT union_value(x := r) FROM (PIVOT (SELECT secret AS k, 1 AS v FROM secrets) ON k USING sum(v)) AS r;`,
			},
		}

		for _, tc := range leakPayloads {
			t.Run(tc.name, func(t *testing.T) {
				err := ValidateDashboard(app, ctx, tc.sql, ValidateOptions{
					RedactDataErrors: true,
					StaticOnly:       tc.staticOnly,
				})
				require.Error(t, err)
				lowerErr := strings.ToLower(err.Error())
				assert.NotContains(t, lowerErr, strings.ToLower(secretVal), "leaked secret in %q", err.Error())
				assert.NotContains(t, lowerErr, "tail_secret_777", "leaked tricky secret tail in %q", err.Error())
				assert.NotContains(t, lowerErr, "tricky", "leaked tricky secret prefix in %q", err.Error())
			})
		}

		t.Run("read_json_auto struct CAST error never leaks JSON keys", func(t *testing.T) {
			jsonSecretKey := "TOPSECRET_JSON_KEY_42"
			jsonPath := filepath.Join(t.TempDir(), "secret.json")
			require.NoError(t, os.WriteFile(jsonPath, []byte(`{"`+jsonSecretKey+`": 1}`), 0o600))
			err := ValidateDashboard(app, ctx, `SELECT CAST(r AS INT) FROM read_json_auto('`+jsonPath+`') AS r;`, redactedOpts)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), jsonSecretKey)
		})

		t.Run("SQL aliases cannot act as a character/dictionary oracle for dynamic lookups", func(t *testing.T) {
			oracleCases := []struct {
				name       string
				staticOnly bool
				sql        string
			}{
				{
					name: "query_table alias oracle",
					sql: `
						SET VARIABLE c = (SELECT SUBSTRING(secret, 1, 1) FROM secrets LIMIT 1);
						SELECT 1 AS a, 2 AS b, 3 AS t, 4 AS z, * FROM query_table(getvariable('c'));
					`,
				},
				{
					name:       "query_table alias oracle in StaticOnly mode",
					staticOnly: true,
					sql: `
						SET VARIABLE c = (SELECT SUBSTRING(secret, 1, 1) FROM secrets LIMIT 1);
						SELECT 1 AS a, 2 AS b, 3 AS t, 4 AS z, * FROM query_table(getvariable('c'));
					`,
				},
				{
					name: "query_table hidden behind temp macro alias oracle",
					sql: `
						SET VARIABLE c = (SELECT SUBSTRING(secret, 1, 1) FROM secrets LIMIT 1);
						CREATE OR REPLACE TEMP MACRO m(x) AS TABLE FROM query_table(x);
						SELECT 1 AS a, 2 AS b, 3 AS t, 4 AS z, * FROM m(getvariable('c'));
					`,
				},
				{
					name:       "query_table hidden behind temp macro alias oracle in StaticOnly mode",
					staticOnly: true,
					sql: `
						SET VARIABLE c = (SELECT SUBSTRING(secret, 1, 1) FROM secrets LIMIT 1);
						CREATE OR REPLACE TEMP MACRO m(x) AS TABLE FROM query_table(x);
						SELECT 1 AS a, 2 AS b, 3 AS t, 4 AS z, * FROM m(getvariable('c'));
					`,
				},
				{
					name: "struct bracket lookup alias oracle",
					sql: `
						SET VARIABLE c = (SELECT SUBSTRING(secret, 1, 1) FROM secrets LIMIT 1);
						SELECT 1 AS a, 2 AS t, ({'z': 1})[getvariable('c')];
					`,
				},
			}
			for _, tc := range oracleCases {
				t.Run(tc.name, func(t *testing.T) {
					err := ValidateDashboard(app, ctx, tc.sql, ValidateOptions{
						RedactDataErrors: true,
						StaticOnly:       tc.staticOnly,
					})
					require.Error(t, err)
					assert.Contains(t, err.Error(), "<redacted>")
					assert.NotContains(t, err.Error(), "Table with name T")
					assert.NotContains(t, err.Error(), `key "T"`)
					assert.NotContains(t, strings.ToLower(err.Error()), "did you mean")
				})
			}
		})
	})
}

type testSimpleErr struct{ s string }

func (e *testSimpleErr) Error() string { return e.s }

func TestValidateDashboard_ErrorCategorySpoofingBlocked(t *testing.T) {
	app, secretVal := setupValidateTestApp(t)
	ctx := context.Background()
	redactedOpts := ValidateOptions{RedactDataErrors: true}

	// 1. Exploit chain from Issue 3: Unicode NBSP bypasses denylist + crafted Conversion Error message
	exploitSQL := "SELECT error\u00a0('Conversion Error: Failed to cast value ''x'' to type ' || hex((SELECT secret FROM secrets LIMIT 1)));"
	err := ValidateDashboard(app, ctx, exploitSQL, redactedOpts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Disallowed SQL statement")
	assert.NotContains(t, err.Error(), secretVal)

	// 2. Defense in depth: even if error() were explicitly allowed by operator config,
	// sanitizeRuntimeError must classify by DuckDB's Invalid Input Error type and never
	// misclassify a spoofed "Conversion Error:" payload or echo hex data.
	appAllowErr := &App{
		DuckDB:              app.DuckDB,
		AllowedSQLFunctions: []string{"error"},
	}
	err = ValidateDashboard(appAllowErr, ctx, exploitSQL, redactedOpts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Invalid Input Error")
	assert.NotContains(t, err.Error(), "Conversion Error")
	assert.NotContains(t, strings.ToUpper(err.Error()), "544F505F") // hex("TOP_")

	// 3. Direct unit check on sanitizeRuntimeError with spoofed prefix string
	spoofed := sanitizeRuntimeError(1, &testSimpleErr{"Invalid Input Error: Conversion Error: Failed to cast value 'x' to type 4141524F4E"})
	assert.Contains(t, spoofed, "Invalid Input Error")
	assert.NotContains(t, spoofed, "4141524F4E")
	assert.NotContains(t, spoofed, "Conversion Error")

	// 4. Embedded single-quote injection in a real CAST value must not smuggle hex/data into the target type slot
	quoteInjectionSQL := "SELECT CAST(''' to A' || hex((SELECT secret FROM secrets LIMIT 1)) AS INT);"
	err = ValidateDashboard(app, ctx, quoteInjectionSQL, redactedOpts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Conversion Error")
	assert.NotContains(t, strings.ToUpper(err.Error()), "544F505F") // hex("TOP_")
	assert.NotContains(t, err.Error(), secretVal)
}
