// SPDX-License-Identifier: MPL-2.0

package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func joinStmts(stmts []string) string {
	return strings.Join(stmts, "\n")
}

func TestBuildPgSetLocalStatements(t *testing.T) {
	t.Run("single string variable", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"tenant_id": "abc"}, "shaper")
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], "postgres_execute")
		assert.Contains(t, stmts[0], "'mydb'")
		assert.Contains(t, stmts[0], "SET LOCAL shaper.tenant_id")
		assert.Contains(t, stmts[0], "abc")
	})

	t.Run("array variable uses postgres array literal", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"regions": []any{"us-east", "eu-west"}}, "shaper")
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], "{us-east,eu-west}")
	})

	t.Run("skips render mode variable", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{
			"_shaper_render_mode": "interactive",
			"tenant_id":          "abc",
		}, "shaper")
		joined := joinStmts(stmts)
		assert.NotContains(t, joined, "render_mode")
		assert.Contains(t, joined, "tenant_id")
	})

	t.Run("empty variables returns empty slice", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{}, "shaper")
		assert.Empty(t, stmts)
	})

	t.Run("only render mode variable returns empty slice", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"_shaper_render_mode": "pdf"}, "shaper")
		assert.Empty(t, stmts)
	})

	t.Run("multiple databases generate SET LOCAL for each", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"db1", "db2"}, map[string]any{"tenant_id": "abc"}, "shaper")
		require.Len(t, stmts, 2)
		joined := joinStmts(stmts)
		assert.Contains(t, joined, "'db1'")
		assert.Contains(t, joined, "'db2'")
	})

	t.Run("custom prefix", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"tenant_id": "abc"}, "myapp")
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], "SET LOCAL myapp.tenant_id")
	})

	t.Run("single quote in value is double-escaped", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"name": "O'Brien"}, "shaper")
		require.Len(t, stmts, 1)
		// Inner PG: O''Brien -> Outer DuckDB: O''''Brien
		assert.Contains(t, stmts[0], "O''''Brien")
	})

	t.Run("single quote in array element is double-escaped", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"names": []any{"O'B"}}, "shaper")
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], "O''''B")
	})

	t.Run("variable name is lowercased", func(t *testing.T) {
		stmts := buildPgSetLocalStatements([]string{"mydb"}, map[string]any{"TenantID": "abc"}, "shaper")
		require.Len(t, stmts, 1)
		assert.Contains(t, stmts[0], "shaper.tenantid")
	})

	t.Run("no databases returns empty slice", func(t *testing.T) {
		stmts := buildPgSetLocalStatements(nil, map[string]any{"tenant_id": "abc"}, "shaper")
		assert.Empty(t, stmts)
	})
}
