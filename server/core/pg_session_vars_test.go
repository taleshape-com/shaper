// SPDX-License-Identifier: MPL-2.0

package core

import (
	"shaper/server/util"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func joinStmts(stmts []string) string {
	return strings.Join(stmts, "\n")
}

func TestValidatePgSessionVarsPrefix(t *testing.T) {
	got, err := ValidatePgSessionVarsPrefix("")
	require.NoError(t, err)
	assert.Equal(t, "shaper", got)

	got, err = ValidatePgSessionVarsPrefix("MyApp_1")
	require.NoError(t, err)
	assert.Equal(t, "myapp_1", got)

	for _, invalid := range []string{
		"my-app",
		"my app",
		"123app",
		"shaper; DROP TABLE x;--",
		"shaper'x",
		"shaper.nested",
		strings.Repeat("a", util.MaxVariableNameLength+1),
	} {
		_, err := ValidatePgSessionVarsPrefix(invalid)
		assert.Error(t, err, "expected error for prefix %q", invalid)
	}
}

func TestFormatPgArrayLiteral(t *testing.T) {
	assert.Equal(t, `{}`, formatPgArrayLiteral(nil))
	assert.Equal(t, `{"us-east","eu-west"}`, formatPgArrayLiteral([]string{"us-east", "eu-west"}))
	// Comma inside element stays within quotes and cannot inject extra array elements
	assert.Equal(t, `{"us-east,admin","eu"}`, formatPgArrayLiteral([]string{"us-east,admin", "eu"}))
	// Literal NULL and empty string are quoted so PostgreSQL preserves them as text
	assert.Equal(t, `{"NULL",""}`, formatPgArrayLiteral([]string{"NULL", ""}))
	// Quotes, backslashes, braces, and single quotes are properly encoded
	assert.Equal(t, `{"a\"b","c\\d","{e}","O'B"}`, formatPgArrayLiteral([]string{`a"b`, `c\d`, `{e}`, "O'B"}))
}

func TestEscapePgEscapeString(t *testing.T) {
	assert.Equal(t, "abc", escapePgEscapeString("abc"))
	assert.Equal(t, "O''Brien", escapePgEscapeString("O'Brien"))
	assert.Equal(t, `\\''; DROP TABLE x; --`, escapePgEscapeString(`\'; DROP TABLE x; --`))
	assert.Equal(t, "line1 line2 ", escapePgEscapeString("line1\nline2\r"))
	assert.Equal(t, "ab", escapePgEscapeString("a\x00b"))
	assert.Equal(t, "ab", escapePgEscapeString("a\x1ab"))
}

func TestBuildPgSetLocalStatements(t *testing.T) {
	t.Run("single string variable", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"tenant_id": "abc"}, "shaper")
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		assert.Equal(t, `SELECT * FROM postgres_query('mydb', 'SELECT set_config(''shaper.tenant_id'', E''abc'', true)')`, stmts[0])
	})

	t.Run("reserved keyword variable names are safely passed to set_config", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{
			"user":  "alice",
			"group": "eng",
			"to":    "2026-01-01",
		}, "shaper")
		require.NoError(t, err)
		require.Len(t, stmts, 3)
		assert.Equal(t, `SELECT * FROM postgres_query('mydb', 'SELECT set_config(''shaper.group'', E''eng'', true)')`, stmts[0])
		assert.Equal(t, `SELECT * FROM postgres_query('mydb', 'SELECT set_config(''shaper.to'', E''2026-01-01'', true)')`, stmts[1])
		assert.Equal(t, `SELECT * FROM postgres_query('mydb', 'SELECT set_config(''shaper.user'', E''alice'', true)')`, stmts[2])
	})

	t.Run("array variable uses quoted postgres array literal", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"regions": []any{"us-east", "eu-west"}}, "shaper")
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		assert.Equal(t, `SELECT * FROM postgres_query('mydb', 'SELECT set_config(''shaper.regions'', E''{"us-east","eu-west"}'', true)')`, stmts[0])
	})

	t.Run("array element with comma and quote is safely quoted", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"regions": []any{"us-east,admin", `a"b`, `c\d`}}, "shaper")
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], `{"us-east,admin","a\\"b","c\\\\d"}`)
	})

	t.Run("skips render mode variable", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{
			"_shaper_render_mode": "interactive",
			"tenant_id":           "abc",
		}, "shaper")
		require.NoError(t, err)
		joined := joinStmts(stmts)
		assert.NotContains(t, joined, "render_mode")
		assert.Contains(t, joined, "tenant_id")
	})

	t.Run("empty variables returns empty slice", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{}, "shaper")
		require.NoError(t, err)
		assert.Empty(t, stmts)
	})

	t.Run("only render mode variable returns empty slice", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"_shaper_render_mode": "pdf"}, "shaper")
		require.NoError(t, err)
		assert.Empty(t, stmts)
	})

	t.Run("multiple databases generate SET LOCAL for each in deterministic variable order", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"db1", "db2"}, map[string]any{"z_var": "1", "a_var": "2"}, "shaper")
		require.NoError(t, err)
		require.Len(t, stmts, 4)
		assert.Contains(t, stmts[0], "'db1'")
		assert.Contains(t, stmts[0], "shaper.a_var")
		assert.Contains(t, stmts[1], "'db1'")
		assert.Contains(t, stmts[1], "shaper.z_var")
		assert.Contains(t, stmts[2], "'db2'")
		assert.Contains(t, stmts[2], "shaper.a_var")
		assert.Contains(t, stmts[3], "'db2'")
		assert.Contains(t, stmts[3], "shaper.z_var")
	})

	t.Run("custom prefix", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"tenant_id": "abc"}, "MyApp")
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], "set_config(''myapp.tenant_id''")
	})

	t.Run("empty prefix defaults to shaper", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"tenant_id": "abc"}, "")
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], "set_config(''shaper.tenant_id''")
	})

	t.Run("invalid prefix returns error", func(t *testing.T) {
		_, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"tenant_id": "abc"}, "bad-prefix")
		assert.Error(t, err)
	})

	t.Run("single quote in value is double-escaped", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"name": "O'Brien"}, "shaper")
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		// Inner PG: E'O''Brien' -> Outer DuckDB: E''O''''Brien''
		assert.Contains(t, stmts[0], "O''''Brien")
	})

	t.Run("backslash and quote in value are safely escaped", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"name": `\'; DROP TABLE x; --`}, "shaper")
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], `E''\\''''; DROP TABLE x; --''`)
	})

	t.Run("single quote in array element is double-escaped", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"names": []any{"O'B"}}, "shaper")
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], `{"O''''B"}`)
	})

	t.Run("variable name is lowercased", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"TenantID": "abc"}, "shaper")
		require.NoError(t, err)
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], "shaper.tenantid")
	})

	t.Run("no databases returns empty slice", func(t *testing.T) {
		stmts, err := buildPgSetLocalStatements(nil, map[string]any{"tenant_id": "abc"}, "shaper")
		require.NoError(t, err)
		assert.Empty(t, stmts)
	})

	t.Run("rejects invalid variable name", func(t *testing.T) {
		_, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"bad;name": "abc"}, "shaper")
		assert.Error(t, err)
	})

	t.Run("rejects case-colliding variable names", func(t *testing.T) {
		_, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"tenant_id": "a", "Tenant_ID": "b"}, "shaper")
		assert.Error(t, err)
	})

	t.Run("rejects unsupported variable type", func(t *testing.T) {
		_, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"tenant_id": 123}, "shaper")
		assert.Error(t, err)
	})

	t.Run("rejects non-string array element", func(t *testing.T) {
		_, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"regions": []any{"us", 42}}, "shaper")
		assert.Error(t, err)
	})

	t.Run("enforces length and array count limits", func(t *testing.T) {
		_, err := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{
			"tenant_id": strings.Repeat("a", util.MaxInputVariableLength+1),
		}, "shaper")
		assert.Error(t, err)

		tooMany := make([]any, util.MaxMultiVariableCount+1)
		for i := range tooMany {
			tooMany[i] = "x"
		}
		_, err = buildPgSetLocalStatements([]string{"mydb"}, map[string]any{
			"regions": tooMany,
		}, "shaper")
		assert.Error(t, err)

		_, err = buildPgSetLocalStatements([]string{"mydb"}, map[string]any{
			"regions": []any{strings.Repeat("a", util.MaxMultiVariableItemLength+1)},
		}, "shaper")
		assert.Error(t, err)
	})
}
