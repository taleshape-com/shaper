// SPDX-License-Identifier: MPL-2.0

package ingest

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestDirectWriterLocalDuckDBAndPostgresGuard(t *testing.T) {
	ctx := context.Background()
	connector, err := duckdb.NewConnector(":memory:", nil)
	require.NoError(t, err)
	sqlDB := sql.OpenDB(connector)
	defer sqlDB.Close()
	dbx := sqlx.NewDb(sqlDB, "duckdb")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("rejects local DuckDB when rejectLocalDuckDB is true (Postgres mode)", func(t *testing.T) {
		w := NewDirectWriter(connector, dbx, logger, true)
		err := w.WriteBatch(ctx, "events", []DirectRecord{
			{ID: "e1", Timestamp: time.Now().UTC(), Data: []byte(`{"name":"alice","score":10}`)},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ingesting into local DuckDB is not supported in Postgres mode")
	})

	t.Run("rejects case-insensitive MEMORY catalog bypass and invalid column names", func(t *testing.T) {
		w := NewDirectWriter(connector, dbx, logger, true)
		err := w.WriteBatch(ctx, "MEMORY.events", []DirectRecord{
			{ID: "e1", Timestamp: time.Now().UTC(), Data: []byte(`{"x":1}`)},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ingesting into local DuckDB is not supported")

		wLocal := NewDirectWriter(connector, dbx, logger, false)
		err = wLocal.WriteBatch(ctx, "bad_cols", []DirectRecord{
			{ID: "e1", Timestamp: time.Now().UTC(), Data: []byte(`{"Foo":1,"foo":2}`)},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting column name")

		err = wLocal.WriteBatch(ctx, "bad_cols", []DirectRecord{
			{ID: "e1", Timestamp: time.Now().UTC(), Data: []byte(`{"bad\u0000col":1}`)},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "control characters")
	})

	t.Run("rejects oversized batches and ensures mid-batch errors do not flush partial rows", func(t *testing.T) {
		w := NewDirectWriter(connector, dbx, logger, false)
		oversized := make([]DirectRecord, MaxDirectIngestRecords+1)
		err := w.WriteBatch(ctx, "too_many", oversized)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "too many records")

		now := time.Now().UTC()
		require.NoError(t, w.WriteBatch(ctx, "atomic_tbl", []DirectRecord{
			{ID: "a1", Timestamp: now, Data: []byte(`{"d":"2026-01-01"}`)},
		}))
		// Second record has invalid date -> entire batch must fail without inserting "a2".
		err = w.WriteBatch(ctx, "atomic_tbl", []DirectRecord{
			{ID: "a2", Timestamp: now, Data: []byte(`{"d":"2026-01-02"}`)},
			{ID: "a3", Timestamp: now, Data: []byte(`{"d":"not-a-date"}`)},
		})
		require.Error(t, err)
		var cnt int
		require.NoError(t, dbx.Get(&cnt, `SELECT COUNT(*) FROM atomic_tbl`))
		assert.Equal(t, 1, cnt, "mid-batch error must not flush earlier rows in the batch")
	})

	t.Run("writes single + batch records and evolves schema on local DuckDB (SQLite mode)", func(t *testing.T) {
		w := NewDirectWriter(connector, dbx, logger, false)
		now := time.Now().UTC()

		err := w.WriteBatch(ctx, "events", []DirectRecord{
			{ID: "e1", Timestamp: now, Data: []byte(`{"name":"alice","score":10}`)},
		})
		require.NoError(t, err)

		// Batch with a new column ("active")
		err = w.WriteBatch(ctx, "events", []DirectRecord{
			{ID: "e2", Timestamp: now, Data: []byte(`{"name":"bob","score":20,"active":true}`)},
			{ID: "e3", Timestamp: now, Data: []byte(`{"name":"carol","score":30,"active":false}`)},
		})
		require.NoError(t, err)

		var count int
		require.NoError(t, dbx.Get(&count, `SELECT COUNT(*) FROM events`))
		assert.Equal(t, 3, count)

		var bobActive bool
		require.NoError(t, dbx.Get(&bobActive, `SELECT active FROM events WHERE _id = 'e2'`))
		assert.True(t, bobActive)
	})

	t.Run("infers VARCHAR for mixed timestamp/date and plain string columns", func(t *testing.T) {
		w := NewDirectWriter(connector, dbx, logger, false)
		now := time.Now().UTC()
		err := w.WriteBatch(ctx, "mixed_str_tbl", []DirectRecord{
			{ID: "m1", Timestamp: now, Data: []byte(`{"ts_col":"2026-01-02T03:04:05Z","date_col":"2026-01-02"}`)},
			{ID: "m2", Timestamp: now, Data: []byte(`{"ts_col":"not-a-timestamp","date_col":"not-a-date"}`)},
		})
		require.NoError(t, err)

		var count int
		require.NoError(t, dbx.Get(&count, `SELECT COUNT(*) FROM mixed_str_tbl`))
		assert.Equal(t, 2, count)

		var colTypes []struct {
			Name string `db:"column_name"`
			Type string `db:"column_type"`
		}
		require.NoError(t, dbx.Select(&colTypes, `SELECT column_name, column_type FROM (DESCRIBE mixed_str_tbl)`))
		typeMap := make(map[string]string, len(colTypes))
		for _, c := range colTypes {
			typeMap[c.Name] = c.Type
		}
		assert.Equal(t, "VARCHAR", typeMap["ts_col"])
		assert.Equal(t, "VARCHAR", typeMap["date_col"])
	})

	t.Run("1-part ingest targets current_schema even when a public schema exists in local DuckDB", func(t *testing.T) {
		_, err := dbx.ExecContext(ctx, `CREATE SCHEMA IF NOT EXISTS public`)
		require.NoError(t, err)

		w := NewDirectWriter(connector, dbx, logger, false)
		w.SetProtectedPostgresSchema("")
		assert.Equal(t, "shaper", w.protectedPostgresSchema)

		err = w.WriteBatch(ctx, "main_events", []DirectRecord{
			{ID: "p1", Timestamp: time.Now().UTC(), Data: []byte(`{"x":42}`)},
		})
		require.NoError(t, err)

		var x float64
		require.NoError(t, dbx.GetContext(ctx, &x, `SELECT x FROM main.main_events WHERE _id = 'p1'`))
		assert.Equal(t, float64(42), x)
	})
}

func TestDirectWriterStoresReturnedID(t *testing.T) {
	ctx := context.Background()
	connector, err := duckdb.NewConnector(":memory:", nil)
	require.NoError(t, err)
	sqlDB := sql.OpenDB(connector)
	defer sqlDB.Close()
	dbx := sqlx.NewDb(sqlDB, "duckdb")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := NewDirectWriter(connector, dbx, logger, false)

	// rec.ID is what the API returns to the client; non-string or empty payload _id values must not override it.
	err = w.WriteBatch(ctx, "id_events", []DirectRecord{
		{ID: "gen-empty", Timestamp: time.Now().UTC(), Data: []byte(`{"_id":"","v":1}`)},
		{ID: "gen-num", Timestamp: time.Now().UTC(), Data: []byte(`{"_id":42,"v":2}`)},
		{ID: "custom", Timestamp: time.Now().UTC(), Data: []byte(`{"_id":"custom","v":3}`)},
	})
	require.NoError(t, err)

	var ids []string
	require.NoError(t, dbx.SelectContext(ctx, &ids, `SELECT _id FROM id_events ORDER BY v`))
	assert.Equal(t, []string{"gen-empty", "gen-num", "custom"}, ids)
}

func TestDirectWriterAttachedPostgresIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres integration test in short mode")
	}
	ctx := context.Background()

	pgContainer, err := tcpostgres.Run(ctx,
		"postgres:16-alpine",
		tcpostgres.WithDatabase("ingestdb"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second)),
	)
	require.NoError(t, err)
	defer func() { _ = testcontainers.TerminateContainer(pgContainer) }()

	connStr, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	connector, err := duckdb.NewConnector(":memory:", nil)
	require.NoError(t, err)
	sqlDB := sql.OpenDB(connector)
	defer sqlDB.Close()
	dbx := sqlx.NewDb(sqlDB, "duckdb")

	_, err = dbx.ExecContext(ctx, "INSTALL postgres; LOAD postgres; ATTACH '"+connStr+"' AS pgdb (TYPE POSTGRES);")
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := NewDirectWriter(connector, dbx, logger, true)
	w.SetProtectedPostgresSchema("shaper")

	// Local DuckDB ingest must still be rejected
	err = w.WriteBatch(ctx, "local_events", []DirectRecord{
		{ID: "l1", Timestamp: time.Now().UTC(), Data: []byte(`{"x":1}`)},
	})
	require.Error(t, err)

	// Ingest targeting Shaper's own Postgres state schema must be rejected
	err = w.WriteBatch(ctx, "pgdb.shaper.users", []DirectRecord{
		{ID: "s1", Timestamp: time.Now().UTC(), Data: []byte(`{"x":1}`)},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "state schema")

	// Creating a same-named local schema ("pgdb") must NOT hijack 2-part "pgdb.remote_events"
	_, err = dbx.ExecContext(ctx, `CREATE SCHEMA IF NOT EXISTS pgdb`)
	require.NoError(t, err)

	// Remote attached Postgres ingest must succeed (via multi-row INSERT fallback),
	// including scalar values written into a JSON column (mixed object + string in "meta").
	now := time.Now().UTC()
	err = w.WriteBatch(ctx, "pgdb.remote_events", []DirectRecord{
		{ID: "r1", Timestamp: now, Data: []byte(`{"event":"signup","count":1,"meta":{"source":"web"}}`)},
		{ID: "r2", Timestamp: now, Data: []byte(`{"event":"purchase","count":2,"meta":"scalar-string-in-json-col"}`)},
	})
	require.NoError(t, err)

	var count int
	require.NoError(t, dbx.GetContext(ctx, &count, `SELECT COUNT(*) FROM pgdb.public.remote_events`))
	assert.Equal(t, 2, count)

	// Schema evolution on remote Postgres table
	err = w.WriteBatch(ctx, "pgdb.remote_events", []DirectRecord{
		{ID: "r3", Timestamp: now, Data: []byte(`{"event":"upgrade","count":3,"plan":"pro"}`)},
	})
	require.NoError(t, err)

	var plan string
	require.NoError(t, dbx.GetContext(ctx, &plan, `SELECT plan FROM pgdb.public.remote_events WHERE _id = 'r3'`))
	assert.Equal(t, "pro", plan)
}
