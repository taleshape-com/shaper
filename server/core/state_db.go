// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"fmt"
	"hash/fnv"
	"regexp"
	"shaper/server/util"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
)

type StateBackend string

const (
	StateBackendNATS     StateBackend = "nats"
	StateBackendSQLite   StateBackend = "sqlite"
	StateBackendPostgres StateBackend = "postgres"
)

const (
	DefaultPostgresSchema = "shaper"

	// Logical names for schema-scoped PostgreSQL advisory locks.
	pgLockNameSchemaMigration = "schema_migration"
	pgLockNameAuthMutation    = "auth_mutation"
	pgLockNameFolderMutation  = "folder_mutation"
	pgLockNameNATSMigration   = "nats_migration"
	pgLockNameStartupDeploy   = "startup_deploy"
	pgLockNameTmpDashboard    = "tmp_dashboard"
)

// Restrict to lowercase unquoted PostgreSQL identifiers (max 63 bytes) so search_path
// and CREATE SCHEMA always refer to the exact same schema without quoting mismatches.
var postgresSchemaRegex = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// ValidatePostgresSchema validates that a Postgres schema name is a safe lowercase SQL identifier.
func ValidatePostgresSchema(schema string) (string, error) {
	if schema == "" {
		return DefaultPostgresSchema, nil
	}
	if !postgresSchemaRegex.MatchString(schema) {
		return "", fmt.Errorf("invalid --postgres-schema %q: must be lowercase and match ^[a-z_][a-z0-9_]{0,62}$", schema)
	}
	if strings.HasPrefix(schema, "pg_") || schema == "information_schema" {
		return "", fmt.Errorf("invalid --postgres-schema %q: reserved PostgreSQL system schema", schema)
	}
	return schema, nil
}

// pgLockKeyForSchema returns a deterministic int64 advisory lock key scoped to the given schema
// and lock name so multiple Shaper instances sharing one PostgreSQL database with different
// schemas do not contend on each other's locks.
func pgLockKeyForSchema(schema string, lockName string) int64 {
	if schema == "" {
		schema = DefaultPostgresSchema
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte("shaper:"))
	_, _ = h.Write([]byte(schema))
	_, _ = h.Write([]byte(":"))
	_, _ = h.Write([]byte(lockName))
	return int64(h.Sum64())
}

// pgNotifyChannelForSchema returns a safe, schema-scoped PostgreSQL LISTEN/NOTIFY identifier (<= 63 chars).
func pgNotifyChannelForSchema(schema string) string {
	if schema == "" {
		schema = DefaultPostgresSchema
	}
	ch := "shaper_events_" + schema
	if len(ch) <= 63 {
		return ch
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(schema))
	return fmt.Sprintf("shaper_events_%s_%08x", schema[:40], h.Sum32())
}

// IsPostgresDB reports whether the given sqlx.DB is backed by PostgreSQL.
func IsPostgresDB(db *sqlx.DB) bool {
	if db == nil {
		return false
	}
	d := db.DriverName()
	return d == "pgx" || d == "postgres" || d == "pgx/v5"
}

// OpenPostgres connects to PostgreSQL using pgx/v5, verifies or creates the target schema,
// and configures search_path and the simple query protocol on every pooled connection.
// It returns the *sqlx.DB and parsed *pgx.ConnConfig (so callers do not need to retain raw DSN strings).
//
// PgBouncer (transaction pooling): if the connection's default search_path already resolves to the
// schema (e.g. via ALTER ROLE ... SET search_path, or search_path in the DSN), no startup parameter
// is sent. Otherwise search_path is sent as a startup parameter, which PgBouncer only accepts when
// it is listed in track_extra_parameters (PgBouncer >= 1.20).
func OpenPostgres(ctx context.Context, dsn string, schema string) (*sqlx.DB, *pgx.ConnConfig, error) {
	validSchema, err := ValidatePostgresSchema(schema)
	if err != nil {
		return nil, nil, err
	}

	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		// Do not wrap the raw pgx ParseConfig error as it may echo the DSN containing credentials.
		return nil, nil, fmt.Errorf("invalid postgres connection string (check URL/DSN syntax and credentials)")
	}
	// Use simple query protocol on both initConn and pooled connections so PgBouncer transaction
	// pooling works without prepared-statement errors during startup and steady state.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	// Ensure the target schema exists before setting search_path.
	// Check information_schema first so least-privilege database users without CREATE ON DATABASE
	// still succeed when a DBA has pre-created the schema.
	initConn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to connect to postgres: %s", util.RedactDSNInError(err, dsn))
	}
	var schemaExists bool
	checkErr := initConn.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)`,
		validSchema,
	).Scan(&schemaExists)
	var execErr error
	if checkErr == nil && !schemaExists {
		_, execErr = initConn.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS "%s"`, validSchema))
		if execErr == nil {
			// Restrict Shaper's state schema (which may hold dynamic JWT secrets in kv_store) from PUBLIC
			// so least-privilege roles attached to DuckDB on the same database cannot read it by default.
			_, _ = initConn.Exec(ctx, fmt.Sprintf(`REVOKE ALL ON SCHEMA "%s" FROM PUBLIC`, validSchema))
		}
	}
	// If the default search_path already resolves to the target schema, avoid sending search_path
	// as a startup parameter (poolers like PgBouncer reject unknown startup parameters by default).
	var defaultSchema *string
	needsSearchPathParam := true
	if checkErr == nil && execErr == nil {
		if err := initConn.QueryRow(ctx, `SELECT current_schema()`).Scan(&defaultSchema); err == nil &&
			defaultSchema != nil && *defaultSchema == validSchema {
			needsSearchPathParam = false
		}
	}
	_ = initConn.Close(ctx)
	if checkErr != nil {
		return nil, nil, fmt.Errorf("failed to inspect postgres schema %q: %w", validSchema, checkErr)
	}
	if execErr != nil {
		return nil, nil, fmt.Errorf("failed to create postgres schema %q: %w", validSchema, execErr)
	}

	poolCfg := cfg.Copy()
	if needsSearchPathParam {
		if poolCfg.RuntimeParams == nil {
			poolCfg.RuntimeParams = make(map[string]string)
		}
		poolCfg.RuntimeParams["search_path"] = validSchema
	}

	sqlDB := stdlib.OpenDB(*poolCfg)
	sqlDB.SetMaxOpenConns(25)
	sqlDB.SetMaxIdleConns(5)

	dbx := sqlx.NewDb(sqlDB, "pgx")
	if err := dbx.PingContext(ctx); err != nil {
		_ = dbx.Close()
		safeErr := util.RedactDSNInError(err, dsn)
		if needsSearchPathParam && strings.Contains(strings.ToLower(safeErr), "unsupported startup parameter") {
			return nil, nil, fmt.Errorf("failed to connect to postgres: the server or connection pooler rejected the search_path startup parameter. "+
				"For PgBouncer, add search_path to track_extra_parameters (PgBouncer >= 1.20), or set the role's default schema with "+
				"ALTER ROLE <user> SET search_path = %s: %s", validSchema, safeErr)
		}
		return nil, nil, fmt.Errorf("failed to ping postgres: %s", safeErr)
	}
	// Verify the effective schema so a pooler that silently ignores search_path cannot cause
	// state tables to be created in the wrong schema.
	var effectiveSchema *string
	if err := dbx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&effectiveSchema); err != nil {
		_ = dbx.Close()
		return nil, nil, fmt.Errorf("failed to verify postgres schema: %w", err)
	}
	if effectiveSchema == nil || *effectiveSchema != validSchema {
		_ = dbx.Close()
		got := "<none>"
		if effectiveSchema != nil {
			got = *effectiveSchema
		}
		return nil, nil, fmt.Errorf("postgres search_path resolves to schema %q instead of %q. "+
			"If you use a connection pooler such as PgBouncer, make sure search_path is not in ignore_startup_parameters "+
			"(use track_extra_parameters instead) or set ALTER ROLE <user> SET search_path = %s", got, validSchema, validSchema)
	}
	return dbx, poolCfg, nil
}

// AcquirePostgresAdvisoryLock acquires a schema-scoped transaction advisory lock on Postgres
// (compatible with both direct Postgres and PgBouncer transaction pooling) and returns a release
// function that unlocks and closes the holding transaction. It is a no-op on SQLite.
func AcquirePostgresAdvisoryLock(ctx context.Context, db *sqlx.DB, schema string, lockName string) (func(), error) {
	if !IsPostgresDB(db) {
		return func() {}, nil
	}
	tx, err := beginWriteTx(ctx, db, pgLockKeyForSchema(schema, lockName))
	if err != nil {
		return nil, err
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			// Rollback releases pg_advisory_xact_lock cleanly.
			_ = tx.Rollback()
		})
	}
	return release, nil
}

// beginWriteTx begins a write transaction with appropriate locking for SQLite or Postgres.
func beginWriteTx(ctx context.Context, db *sqlx.DB, pgLockKey int64) (*sqlx.Tx, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if IsPostgresDB(db) && pgLockKey != 0 {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, pgLockKey); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("failed to acquire postgres advisory lock: %w", err)
		}
	}
	return tx, nil
}
