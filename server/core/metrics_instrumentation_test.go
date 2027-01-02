// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"shaper/server/metrics"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func scrapeDefaultMetrics(t *testing.T) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.String()
}

func TestDBQueryAndTaskMetricsInstrumentation(t *testing.T) {
	ctx := context.Background()
	m, err := metrics.Init(ctx, metrics.Config{
		ServiceName: "shaper",
		Version:     "test-1.0",
		NodeID:      "node-metrics-test",
	})
	require.NoError(t, err)
	defer func() { _ = m.Shutdown(ctx) }()

	sdb, err := sqlx.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer sdb.Close()
	require.NoError(t, InitSQLite(sdb))

	ddb, err := sqlx.Open("duckdb", "")
	require.NoError(t, err)
	defer ddb.Close()
	_, err = initDuckDB(ddb)
	require.NoError(t, err)

	app := &App{
		Name:   "shaper",
		NodeID: "node-metrics-test",
		Sqlite: sdb,
		DuckDB: ddb,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	// 1. Persisted dashboard query records dashboard_id in shaper_db_query_duration_seconds.
	_, err = QueryDashboard(app, ctx, DashboardQuery{
		ID:      "dash_revenue_42",
		Content: "SELECT 1 AS revenue;",
	}, url.Values{}, nil)
	require.NoError(t, err)

	// 2. Temporary dashboard query normalizes dashboard_id to "temporary".
	_, err = QueryDashboard(app, ctx, DashboardQuery{
		ID:      TMP_DASHBOARD_PREFIX + "ephemeral_xyz",
		Content: "SELECT 2 AS preview_val;",
	}, url.Values{}, nil)
	require.NoError(t, err)

	// 3. Manual task success & failure record task count, duration, errors, and task DB query duration.
	resOK, err := ManualTaskRun(app, ctx, "SELECT 1;")
	require.NoError(t, err)
	require.True(t, resOK.Success)

	resFail, err := ManualTaskRun(app, ctx, "SELECT * FROM nonexistent_metrics_table;")
	require.NoError(t, err)
	require.False(t, resFail.Success)

	// 4. Canceled task context classifies as "canceled".
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, _ = ManualTaskRun(app, canceledCtx, "SELECT 1;")

	// 5. Redacted ValidateDashboard records DB query duration under source="validate".
	require.NoError(t, ValidateDashboard(app, ctx, "SELECT 1 AS ok;", ValidateOptions{RedactDataErrors: true}))

	body := scrapeDefaultMetrics(t)

	assert.Contains(t, body, `shaper_db_query_duration_seconds_count{dashboard_id="dash_revenue_42",source="dashboard",status="ok"} 1`)
	assert.Contains(t, body, `shaper_db_query_duration_seconds_count{dashboard_id="temporary",source="dashboard",status="ok"} 1`)
	assert.NotContains(t, body, "ephemeral_xyz")

	assert.Contains(t, body, `shaper_db_query_duration_seconds_count{dashboard_id="",source="task",status="ok"} 1`)
	assert.Contains(t, body, `shaper_db_query_duration_seconds_count{dashboard_id="",source="task",status="error"} 1`)
	assert.Contains(t, body, `shaper_db_query_duration_seconds_count{dashboard_id="",source="validate",status="ok"} 1`)

	assert.Contains(t, body, `shaper_task_runs_total{run_type="manual",status="success",task_id="manual",task_name="manual"} 1`)
	assert.Contains(t, body, `shaper_task_runs_total{run_type="manual",status="error",task_id="manual",task_name="manual"} 2`)
	assert.Contains(t, body, `shaper_task_errors_total{reason="sql_error",run_type="manual",task_id="manual",task_name="manual"} 1`)
	assert.Contains(t, body, `shaper_task_errors_total{reason="canceled",run_type="manual",task_id="manual",task_name="manual"} 1`)
	assert.Contains(t, body, `shaper_task_duration_seconds_count{run_type="manual",status="success",task_id="manual",task_name="manual"} 1`)
}
