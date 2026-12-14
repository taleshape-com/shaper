// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"

	"shaper/server/util"
)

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

func buildPgSetLocalStatements(pgDatabases []string, variables map[string]any, prefix string) []string {
	var stmts []string
	for _, db := range pgDatabases {
		escapedDB := util.EscapeSQLString(db)
		for k, v := range variables {
			if strings.EqualFold(k, RenderModeVarName) {
				continue
			}
			if !util.IsValidVariableName(k) {
				continue
			}
			lowerK := strings.ToLower(k)
			var pgValue string
			switch val := v.(type) {
			case string:
				pgValue = util.EscapeSQLString(val)
			case []any:
				elements := make([]string, 0, len(val))
				for _, item := range val {
					if str, ok := item.(string); ok {
						elements = append(elements, util.EscapeSQLString(str))
					}
				}
				pgValue = "{" + strings.Join(elements, ",") + "}"
			default:
				continue
			}
			// Inner PG SQL: SET LOCAL prefix.var = 'value'
			// The value is already escaped for PG (single quotes doubled).
			// Now escape the entire inner SQL for the outer DuckDB string.
			innerSQL := fmt.Sprintf("SET LOCAL %s.%s = '%s'", prefix, lowerK, pgValue)
			outerSQL := util.EscapeSQLString(innerSQL)
			stmts = append(stmts, fmt.Sprintf("SELECT * FROM postgres_execute('%s', '%s')", escapedDB, outerSQL))
		}
	}
	return stmts
}

func setupPgSessionVars(ctx context.Context, conn *sqlx.Conn, app *App, variables map[string]any) (bool, error) {
	pgDatabases, err := detectPostgresDatabases(ctx, conn)
	if err != nil {
		return false, err
	}
	if len(pgDatabases) == 0 {
		return false, nil
	}

	filtered := make(map[string]any, len(variables))
	for k, v := range variables {
		if strings.EqualFold(k, RenderModeVarName) {
			continue
		}
		filtered[k] = v
	}
	if len(filtered) == 0 {
		return false, nil
	}

	if _, err := conn.ExecContext(ctx, "BEGIN READ ONLY;"); err != nil {
		return false, fmt.Errorf("beginning read-only transaction: %w", err)
	}

	if _, err := conn.ExecContext(ctx, "SET pg_use_ctid_scan = false;"); err != nil {
		conn.ExecContext(ctx, "ROLLBACK;")
		return false, fmt.Errorf("disabling ctid scan: %w", err)
	}

	for _, stmt := range buildPgSetLocalStatements(pgDatabases, filtered, app.PgSessionVarsPrefix) {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			conn.ExecContext(ctx, "ROLLBACK;")
			return false, fmt.Errorf("setting postgres session variables: %w", err)
		}
	}

	return true, nil
}
