// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"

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
// and configures search_path and simple protocol (PgBouncer transaction-pooling compatible)
// on every pooled connection. It returns the *sqlx.DB and parsed *pgx.ConnConfig (so callers
// do not need to retain raw DSN strings).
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

	// Ensure the target schema exists before setting search_path.
	// Check information_schema first so least-privilege database users without CREATE ON DATABASE
	// still succeed when a DBA has pre-created the schema.
	initConn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to connect to postgres: %w", err)
	}
	var schemaExists bool
	checkErr := initConn.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)`,
		validSchema,
	).Scan(&schemaExists)
	var execErr error
	if checkErr == nil && !schemaExists {
		_, execErr = initConn.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS "%s"`, validSchema))
	}
	_ = initConn.Close(ctx)
	if checkErr != nil {
		return nil, nil, fmt.Errorf("failed to inspect postgres schema %q: %w", validSchema, checkErr)
	}
	if execErr != nil {
		return nil, nil, fmt.Errorf("failed to create postgres schema %q: %w", validSchema, execErr)
	}

	poolCfg := cfg.Copy()
	if poolCfg.RuntimeParams == nil {
		poolCfg.RuntimeParams = make(map[string]string)
	}
	poolCfg.RuntimeParams["search_path"] = validSchema
	// Use simple query protocol so PgBouncer transaction pooling works without prepared-statement errors.
	poolCfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	sqlDB := stdlib.OpenDB(*poolCfg)
	sqlDB.SetMaxOpenConns(25)
	sqlDB.SetMaxIdleConns(5)

	dbx := sqlx.NewDb(sqlDB, "pgx")
	if err := dbx.PingContext(ctx); err != nil {
		_ = dbx.Close()
		return nil, nil, fmt.Errorf("failed to ping postgres: %w", err)
	}
	return dbx, poolCfg, nil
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
