// SPDX-License-Identifier: MPL-2.0

package handler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"shaper/server/core"
	"shaper/server/ingest"
	"testing"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostEventDirectIngestAndErrorSanitization(t *testing.T) {
	connector, err := duckdb.NewConnector(":memory:", nil)
	require.NoError(t, err)
	sqlDB := sql.OpenDB(connector)
	defer sqlDB.Close()
	dbx := sqlx.NewDb(sqlDB, "duckdb")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	writer := ingest.NewDirectWriter(connector, dbx, logger, false)
	app := &core.App{
		StateBackend: core.StateBackendSQLite,
		DuckDB:       dbx,
		Logger:       logger,
		DirectIngest: func(ctx context.Context, tableName string, records []core.DirectIngestRecord) error {
			converted := make([]ingest.DirectRecord, len(records))
			for i, r := range records {
				converted[i] = ingest.DirectRecord{ID: r.ID, Timestamp: r.Timestamp, Data: r.Data}
			}
			return writer.WriteBatch(ctx, tableName, converted)
		},
	}

	e := echo.New()
	e.POST("/api/data/:table_name", PostEvent(app))

	t.Run("ingests single and batch events directly into DuckDB", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/data/http_events", bytes.NewBufferString(`{"kind":"click","val":1}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code)

		req2 := httptest.NewRequest(http.MethodPost, "/api/data/http_events", bytes.NewBufferString(`[{"kind":"view","val":2},{"kind":"buy","val":3}]`))
		req2.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec2 := httptest.NewRecorder()
		e.ServeHTTP(rec2, req2)
		require.Equal(t, http.StatusAccepted, rec2.Code)

		var count int
		require.NoError(t, dbx.Get(&count, `SELECT COUNT(*) FROM http_events`))
		assert.Equal(t, 3, count)
	})

	t.Run("returns client-safe 400 on validation errors", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/data/bad_cols", bytes.NewBufferString(`{"Dup":1,"dup":2}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), "conflicting column name")
	})

	t.Run("sanitizes internal DB driver errors instead of leaking them to HTTP callers", func(t *testing.T) {
		failingApp := &core.App{
			StateBackend: core.StateBackendPostgres,
			Logger:       logger,
			DirectIngest: func(ctx context.Context, tableName string, records []core.DirectIngestRecord) error {
				return errors.New("pq: password authentication failed for user internal_svc at 10.0.0.5")
			},
		}
		eFail := echo.New()
		eFail.POST("/api/data/:table_name", PostEvent(failingApp))

		req := httptest.NewRequest(http.MethodPost, "/api/data/events", bytes.NewBufferString(`{"a":1}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		eFail.ServeHTTP(rec, req)
		require.Equal(t, http.StatusInternalServerError, rec.Code)
		var resp SingleEventResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "Failed to ingest event", resp.Error)
		assert.NotContains(t, rec.Body.String(), "10.0.0.5")
		assert.NotContains(t, rec.Body.String(), "internal_svc")
	})
}
