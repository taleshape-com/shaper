// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"shaper/server/util"
)

const (
	DefaultPgSessionVarsPrefix = "shaper"
	pgRollbackTimeout          = 5 * time.Second
)

// ValidatePgSessionVarsPrefix validates and normalizes the PostgreSQL session
// variable namespace prefix. An empty string defaults to "shaper".
func ValidatePgSessionVarsPrefix(prefix string) (string, error) {
	if prefix == "" {
		return DefaultPgSessionVarsPrefix, nil
	}
	if !util.IsValidVariableName(prefix) {
		return "", fmt.Errorf("invalid pg-session-vars-prefix %q: must match ^[a-zA-Z_][a-zA-Z0-9_]*$ and be at most %d characters", prefix, util.MaxVariableNameLength)
	}
	return strings.ToLower(prefix), nil
}

// disablePgCtidScanIfAvailable sets pg_use_ctid_scan = false on db if the
// DuckDB postgres extension is loaded. This must be called before
// SET lock_configuration = true so parallel scan workers stay on the same
// PostgreSQL transaction connection where SET LOCAL variables are defined.
func disablePgCtidScanIfAvailable(ctx context.Context, db *sqlx.DB) error {
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM duckdb_settings() WHERE name = 'pg_use_ctid_scan'").Scan(&count); err != nil {
		return fmt.Errorf("checking pg_use_ctid_scan setting: %w", err)
	}
	if count > 0 {
		if _, err := db.ExecContext(ctx, "SET GLOBAL pg_use_ctid_scan = false;"); err != nil {
			return fmt.Errorf("disabling pg_use_ctid_scan: %w", err)
		}
	}
	return nil
}

// ensurePgCtidScanDisabled verifies that pg_use_ctid_scan is false on conn.
// If it is already false (the normal case when configured before
// lock_configuration = true), no SET statement is executed. Otherwise it
// attempts to disable it and fails closed if configuration is locked.
func ensurePgCtidScanDisabled(ctx context.Context, conn *sqlx.Conn) error {
	var value string
	err := conn.QueryRowContext(ctx, "SELECT value FROM duckdb_settings() WHERE name = 'pg_use_ctid_scan'").Scan(&value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("checking pg_use_ctid_scan setting: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(value), "false") {
		return nil
	}
	if _, err := conn.ExecContext(ctx, "SET pg_use_ctid_scan = false;"); err != nil {
		return fmt.Errorf("disabling ctid scan (ensure PostgreSQL is loaded in init-sql before lock_configuration, or pass --no-pg-session-vars): %w", err)
	}
	return nil
}

func rollbackPgTransaction(app *App, conn *sqlx.Conn) {
	rollbackCtx, cancel := context.WithTimeout(context.Background(), pgRollbackTimeout)
	defer cancel()
	if _, err := conn.ExecContext(rollbackCtx, "ROLLBACK;"); err != nil && app != nil && app.Logger != nil {
		app.Logger.Error("Failed to roll back PostgreSQL session variable transaction", "error", err)
	}
}

func detectPostgresDatabases(ctx context.Context, conn *sqlx.Conn) ([]string, error) {
	rows, err := conn.QueryxContext(ctx, "SELECT database_name FROM duckdb_databases() WHERE type = 'postgres';")
	if err != nil {
		return nil, fmt.Errorf("detecting postgres databases: %w", err)
	}
	defer rows.Close()

	var databases []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scanning postgres database name: %w", err)
		}
		databases = append(databases, name)
	}
	return databases, rows.Err()
}

// formatPgArrayLiteral encodes a slice of strings as a PostgreSQL text[]
// literal with every element double-quoted and properly escaped, preventing
// comma, quote, brace, backslash, empty-string, or literal "NULL" injection.
func formatPgArrayLiteral(items []string) string {
	elements := make([]string, len(items))
	for i, item := range items {
		escaped := strings.ReplaceAll(item, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		elements[i] = `"` + escaped + `"`
	}
	return "{" + strings.Join(elements, ",") + "}"
}

// escapePgEscapeString escapes a value for a PostgreSQL E'...' string literal,
// which behaves consistently regardless of standard_conforming_strings.
// Control character handling (\x00, \x1a, \n, \r) matches util.EscapeSQLString
// so DuckDB getvariable() and PostgreSQL current_setting() observe identical values.
func escapePgEscapeString(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\x00', '\x1a':
			// PostgreSQL text values cannot contain NUL bytes; also strip Ctrl+Z
			// to match util.EscapeSQLString.
			continue
		case '\\':
			sb.WriteString(`\\`)
		case '\'':
			sb.WriteString(`''`)
		case '\n', '\r':
			sb.WriteByte(' ')
		default:
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}

func buildPgSetLocalStatements(pgDatabases []string, variables map[string]any, prefix string) ([]string, error) {
	if len(pgDatabases) == 0 || len(variables) == 0 {
		return nil, nil
	}

	validPrefix, err := ValidatePgSessionVarsPrefix(prefix)
	if err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(variables))
	for k := range variables {
		if strings.EqualFold(k, RenderModeVarName) {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	sort.Strings(keys)

	type pgVar struct {
		lowerName string
		rawValue  string
	}
	resolved := make([]pgVar, 0, len(keys))
	seenLower := make(map[string]string, len(keys))
	for _, k := range keys {
		if !util.IsValidVariableName(k) {
			return nil, fmt.Errorf("invalid variable name %q: must match ^[a-zA-Z_][a-zA-Z0-9_]*$ and be at most %d characters", k, util.MaxVariableNameLength)
		}
		lowerK := strings.ToLower(k)
		if prev, exists := seenLower[lowerK]; exists {
			return nil, fmt.Errorf("duplicate variable name differing only in case: %q and %q", prev, k)
		}
		seenLower[lowerK] = k

		v := variables[k]
		var rawValue string
		switch val := v.(type) {
		case string:
			if len(val) > util.MaxInputVariableLength {
				return nil, fmt.Errorf("variable %q value exceeds maximum allowed length of %d characters", k, util.MaxInputVariableLength)
			}
			rawValue = val
		case []any:
			if len(val) > util.MaxMultiVariableCount {
				return nil, fmt.Errorf("variable %q array size (%d) exceeds maximum allowed count of %d", k, len(val), util.MaxMultiVariableCount)
			}
			elements := make([]string, 0, len(val))
			for _, item := range val {
				str, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("invalid type in array for key %s: %T", k, item)
				}
				if len(str) > util.MaxMultiVariableItemLength {
					return nil, fmt.Errorf("variable %q array item exceeds maximum allowed length of %d characters", k, util.MaxMultiVariableItemLength)
				}
				elements = append(elements, str)
			}
			rawValue = formatPgArrayLiteral(elements)
		default:
			return nil, fmt.Errorf("unsupported type for key %s: %T", k, v)
		}
		resolved = append(resolved, pgVar{lowerName: lowerK, rawValue: rawValue})
	}

	stmts := make([]string, 0, len(pgDatabases)*len(resolved))
	for _, db := range pgDatabases {
		escapedDB := util.EscapeSQLString(db)
		for _, rv := range resolved {
			// Use postgres_query with SELECT set_config(..., true) instead of
			// postgres_execute + SET LOCAL so it works on READ_ONLY attached
			// PostgreSQL catalogs, avoids PostgreSQL reserved-keyword syntax
			// errors (e.g. "user", "group", "from", "to"), and avoids 63-byte
			// identifier truncation. Inner PG SQL uses E'...' so escaping is
			// independent of standard_conforming_strings; outer DuckDB string
			// literal escapes single quotes via util.EscapeSQLString.
			paramName := validPrefix + "." + rv.lowerName
			innerSQL := fmt.Sprintf("SELECT set_config('%s', E'%s', true)", paramName, escapePgEscapeString(rv.rawValue))
			outerSQL := util.EscapeSQLString(innerSQL)
			stmts = append(stmts, fmt.Sprintf("SELECT * FROM postgres_query('%s', '%s')", escapedDB, outerSQL))
		}
	}
	return stmts, nil
}

func setupPgSessionVars(ctx context.Context, conn *sqlx.Conn, app *App, variables map[string]any) (bool, error) {
	pgDatabases, err := detectPostgresDatabases(ctx, conn)
	if err != nil {
		return false, err
	}
	if len(pgDatabases) == 0 {
		return false, nil
	}

	stmts, err := buildPgSetLocalStatements(pgDatabases, variables, app.PgSessionVarsPrefix)
	if err != nil {
		return false, err
	}
	if len(stmts) == 0 {
		return false, nil
	}

	if err := ensurePgCtidScanDisabled(ctx, conn); err != nil {
		return false, err
	}

	if _, err := conn.ExecContext(ctx, "BEGIN READ ONLY;"); err != nil {
		return false, fmt.Errorf("beginning read-only transaction: %w", err)
	}

	for _, stmt := range stmts {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			rollbackPgTransaction(app, conn)
			return false, fmt.Errorf("setting postgres session variables: %w", err)
		}
	}

	return true, nil
}
