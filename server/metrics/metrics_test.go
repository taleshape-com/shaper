// SPDX-License-Identifier: MPL-2.0

package metrics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func scrapeMetrics(t *testing.T, m *Metrics) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.String()
}

func TestPrometheusExcludesDefaultGoMetricsAndIncludesShaperMetrics(t *testing.T) {
	startTime := time.Unix(1750000000, 0)
	m, err := New(context.Background(), Config{
		ServiceName: "shaper",
		Version:     "1.2.3",
		NodeID:      "node-abc123",
		StartTime:   startTime,
	})
	require.NoError(t, err)
	defer func() { _ = m.Shutdown(context.Background()) }()

	ctx := context.Background()
	m.RecordHTTPRequest(ctx, http.MethodGet, "/api/dashboards/:id", http.StatusOK, 42*time.Millisecond, "")
	m.RecordHTTPRequest(ctx, http.MethodGet, "/api/dashboards/:id", http.StatusRequestTimeout, 5*time.Second, ReasonQueryTimeout)
	m.RecordHTTPRequest(ctx, "WEIRDVERB", "/api/sql", http.StatusMethodNotAllowed, 2*time.Millisecond, ReasonMethodNotAllowed)

	m.RecordDBQuery(ctx, "dashboard", "dash_sales_1", 1500*time.Millisecond, nil)
	m.RecordDBQuery(ctx, "dashboard", "shaper-tmp.ephemeral999", 200*time.Millisecond, errors.New("boom"))
	m.RecordDBQuery(ctx, "sql", "", 50*time.Millisecond, nil)

	m.RecordTaskRun(ctx, "task_1", "Daily ETL", "single", 2300*time.Millisecond, true, "")
	m.RecordTaskRun(ctx, "task_2", "Broken Sync", "all", 400*time.Millisecond, false, TaskReasonSQLError)

	m.RecordSnapshot(ctx, true, 12*time.Second)
	m.RecordSnapshotSQLiteDuration(ctx, 2*time.Second)
	m.RecordSnapshotDuckDBDuration(ctx, 10*time.Second)

	body := scrapeMetrics(t, m)

	// Default Go/process/promhttp metrics must NOT be present.
	for _, forbidden := range []string{
		"go_goroutines",
		"go_gc_",
		"go_memstats_",
		"go_threads",
		"go_info",
		"process_cpu_seconds_total",
		"process_resident_memory_bytes",
		"promhttp_metric_handler_",
		"otel_scope_info",
	} {
		assert.NotContains(t, body, forbidden, "unexpected default metric %q found in /metrics", forbidden)
	}

	// Build info & start time (restart detection).
	assert.Contains(t, body, `shaper_build_info{arch="`+runtime.GOARCH+`",node_id="node-abc123",os="`+runtime.GOOS+`"`)
	assert.Contains(t, body, `version="1.2.3"`)
	assert.Contains(t, body, "shaper_start_time_seconds 1.75e+09")

	// OTel target_info carries multi-node identity.
	assert.Contains(t, body, `target_info{`)
	assert.Contains(t, body, `service_instance_id="node-abc123"`)
	assert.Contains(t, body, `service_version="1.2.3"`)

	// HTTP request count, duration, and errors with reason.
	assert.Contains(t, body, `shaper_http_requests_total{method="GET",route="/api/dashboards/:id",status="200"} 1`)
	assert.Contains(t, body, `shaper_http_requests_total{method="OTHER",route="/api/sql",status="405"} 1`)
	assert.Contains(t, body, `shaper_http_request_duration_seconds_count{method="GET",route="/api/dashboards/:id",status="200"} 1`)
	assert.Contains(t, body, `shaper_http_request_errors_total{method="GET",reason="query_timeout",route="/api/dashboards/:id",status="408"} 1`)
	assert.Contains(t, body, `shaper_http_request_errors_total{method="OTHER",reason="method_not_allowed",route="/api/sql",status="405"} 1`)

	// DB query duration with dashboard_id (and shaper-tmp.* normalized to "temporary").
	assert.Contains(t, body, `shaper_db_query_duration_seconds_count{dashboard_id="dash_sales_1",source="dashboard",status="ok"} 1`)
	assert.Contains(t, body, `shaper_db_query_duration_seconds_count{dashboard_id="temporary",source="dashboard",status="error"} 1`)
	assert.NotContains(t, body, "ephemeral999")
	assert.Contains(t, body, `shaper_db_query_duration_seconds_count{dashboard_id="",source="sql",status="ok"} 1`)

	// Task count, duration, and errors per task.
	assert.Contains(t, body, `shaper_task_runs_total{run_type="single",status="success",task_id="task_1",task_name="Daily ETL"} 1`)
	assert.Contains(t, body, `shaper_task_duration_seconds_count{run_type="single",status="success",task_id="task_1",task_name="Daily ETL"} 1`)
	assert.Contains(t, body, `shaper_task_runs_total{run_type="all",status="error",task_id="task_2",task_name="Broken Sync"} 1`)
	assert.Contains(t, body, `shaper_task_errors_total{reason="sql_error",run_type="all",task_id="task_2",task_name="Broken Sync"} 1`)

	// System and snapshot metrics remain intact.
	assert.Contains(t, body, "system_memory_bytes{")
	assert.Contains(t, body, "system_disk_space_bytes{")
	assert.Contains(t, body, "system_cpu_usage_percent ")
	assert.Contains(t, body, `shaper_snapshot_total{status="success"} 1`)
	assert.Contains(t, body, "shaper_snapshot_duration_total_seconds_count 1")
	assert.Contains(t, body, "shaper_snapshot_sqlite_duration_seconds_count 1")
	assert.Contains(t, body, "shaper_snapshot_duckdb_duration_seconds_count 1")
}

func TestOTLPHTTPPushAndShutdownFlush(t *testing.T) {
	var (
		mu             sync.Mutex
		receivedReqs   []*colmetricspb.ExportMetricsServiceRequest
		receivedAuth   string
		receivedCustom string
		receivedPath   string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req colmetricspb.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		receivedReqs = append(receivedReqs, &req)
		receivedAuth = r.Header.Get("Authorization")
		receivedCustom = r.Header.Get("X-Tenant")
		receivedPath = r.URL.Path
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	m, err := New(context.Background(), Config{
		ServiceName:  "shaper",
		Version:      "2.0.0",
		NodeID:       "ecs-task-42",
		OTLPEndpoint: srv.URL,
		OTLPProtocol: "http/protobuf",
		OTLPHeaders:  "Authorization=Bearer secret-tok, X-Tenant=acme",
		OTLPInterval: 10 * time.Second,
	})
	require.NoError(t, err)
	require.True(t, m.OTLPEnabled())

	ctx := context.Background()
	m.RecordHTTPRequest(ctx, http.MethodPost, "/api/sql", http.StatusBadRequest, 12*time.Millisecond, ReasonInvalidSQL)
	m.RecordDBQuery(ctx, "dashboard", "dash_kpi", 3200*time.Millisecond, nil)
	m.RecordTaskRun(ctx, "t_sync", "Hourly Sync", "single", 750*time.Millisecond, true, "")

	// Shutdown must flush metrics to the OTLP collector before returning.
	require.NoError(t, m.Shutdown(ctx))

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, receivedReqs, "expected OTLP push on shutdown flush")
	assert.Equal(t, "/v1/metrics", receivedPath)
	assert.Equal(t, "Bearer secret-tok", receivedAuth)
	assert.Equal(t, "acme", receivedCustom)

	// Collect exported resource attributes and metric names across received batches.
	resAttrs := map[string]string{}
	metricNames := map[string]bool{}
	for _, req := range receivedReqs {
		for _, rm := range req.ResourceMetrics {
			if rm.Resource != nil {
				for _, kv := range rm.Resource.Attributes {
					resAttrs[kv.Key] = kv.Value.GetStringValue()
				}
			}
			for _, sm := range rm.ScopeMetrics {
				for _, metric := range sm.Metrics {
					metricNames[metric.Name] = true
				}
			}
		}
	}

	assert.Equal(t, "shaper", resAttrs["service.name"])
	assert.Equal(t, "2.0.0", resAttrs["service.version"])
	assert.Equal(t, "ecs-task-42", resAttrs["service.instance.id"])
	assert.Equal(t, runtime.GOARCH, resAttrs["host.arch"])
	assert.NotEmpty(t, resAttrs["os.type"])

	for _, expected := range []string{
		"shaper.http.requests",
		"shaper.http.request.duration",
		"shaper.http.request.errors",
		"shaper.db.query.duration",
		"shaper.task.runs",
		"shaper.task.duration",
		"shaper.start_time",
		"shaper.build.info",
	} {
		assert.True(t, metricNames[expected], "expected OTLP metric %q to be pushed", expected)
	}
}

func TestOTLPEnvConfigurationAndValidation(t *testing.T) {
	t.Run("OTEL_EXPORTER_OTLP_ENDPOINT enables OTLP push", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
		t.Setenv("OTEL_METRICS_EXPORTER", "")
		m, err := New(context.Background(), Config{Version: "dev"})
		require.NoError(t, err)
		assert.True(t, m.OTLPEnabled())
		shutCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = m.Shutdown(shutCtx)
	})

	t.Run("OTEL_METRICS_EXPORTER=none disables env OTLP push", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
		t.Setenv("OTEL_METRICS_EXPORTER", "none")
		m, err := New(context.Background(), Config{Version: "dev"})
		require.NoError(t, err)
		assert.False(t, m.OTLPEnabled())
		_ = m.Shutdown(context.Background())
	})

	t.Run("grpc protocol creates exporter cleanly", func(t *testing.T) {
		m, err := New(context.Background(), Config{
			Version:      "dev",
			OTLPEndpoint: "127.0.0.1:4317",
			OTLPProtocol: "grpc",
			OTLPInsecure: true,
		})
		require.NoError(t, err)
		assert.True(t, m.OTLPEnabled())
		shutCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = m.Shutdown(shutCtx)
	})

	t.Run("invalid protocol returns error", func(t *testing.T) {
		_, err := New(context.Background(), Config{
			OTLPEndpoint: "http://127.0.0.1:4318",
			OTLPProtocol: "websocket",
		})
		require.Error(t, err)
		assert.True(t, strings.Contains(err.Error(), "invalid OTLP metrics protocol"))
	})

	t.Run("ParseOTLPHeaders preserves plus in base64, validates keys/values, and redacts secrets on error", func(t *testing.T) {
		h, err := ParseOTLPHeaders("Authorization=Basic dXNlcjphK2I+cA==, X-Api-Key=tok%20with%20space")
		require.NoError(t, err)
		assert.Equal(t, "Basic dXNlcjphK2I+cA==", h["Authorization"])
		assert.Equal(t, "tok with space", h["X-Api-Key"])

		// Malformed entry must NOT echo the secret in the error message.
		_, err = ParseOTLPHeaders("Authorization: Bearer super-secret-token")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "super-secret-token")

		// Empty key must NOT echo the secret value.
		_, err = ParseOTLPHeaders("=another-secret")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "another-secret")

		// Invalid header key characters and CRLF injection must be rejected.
		_, err = ParseOTLPHeaders("Bad Header=val")
		require.Error(t, err)
		_, err = ParseOTLPHeaders("X-Test=val%0d%0aInjected:1")
		require.Error(t, err)
	})

	t.Run("ValidateOTLPEndpoint enforces http/https schemes and normalizes base URLs", func(t *testing.T) {
		u, err := ValidateOTLPEndpoint("https://collector.example.com:4318", "http/protobuf", false)
		require.NoError(t, err)
		assert.Equal(t, "https://collector.example.com:4318/v1/metrics", u)

		u, err = ValidateOTLPEndpoint("https://collector.example.com/custom/v1/metrics", "http/protobuf", false)
		require.NoError(t, err)
		assert.Equal(t, "https://collector.example.com/custom/v1/metrics", u)

		u, err = ValidateOTLPEndpoint("collector.example.com:4317", "grpc", false)
		require.NoError(t, err)
		assert.Equal(t, "https://collector.example.com:4317", u)

		u, err = ValidateOTLPEndpoint("127.0.0.1:4317", "grpc", true)
		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:4317", u)

		// Reject non-http(s) schemes (prevents silent TLS downgrade via grpcs:// or typos).
		_, err = ValidateOTLPEndpoint("grpcs://collector.example.com:4317", "grpc", false)
		require.Error(t, err)
		_, err = ValidateOTLPEndpoint("htps://collector.example.com:4318", "http/protobuf", false)
		require.Error(t, err)
		_, err = ValidateOTLPEndpoint("http://", "grpc", false)
		require.Error(t, err)
		_, err = ValidateOTLPEndpoint("localhost:4318/v1/metrics", "http/protobuf", false)
		require.Error(t, err)
	})

	t.Run("sanitizeEndpointForLog strips credentials and query parameters", func(t *testing.T) {
		clean := sanitizeEndpointForLog("https://user:s3cr3t@collector.example.com:4318/v1/metrics?api_key=tok123#frag")
		assert.Equal(t, "https://collector.example.com:4318/v1/metrics", clean)
		assert.NotContains(t, clean, "s3cr3t")
		assert.NotContains(t, clean, "tok123")
	})

	t.Run("OTEL_METRICS_EXPORTER=otlp enables default OTLP exporter", func(t *testing.T) {
		t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
		m, err := New(context.Background(), Config{Version: "dev"})
		require.NoError(t, err)
		assert.True(t, m.OTLPEnabled())
		shutCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_ = m.Shutdown(shutCtx)
	})

	t.Run("explicit OTLP endpoint overrides stale env path and insecure settings", func(t *testing.T) {
		var receivedPath string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			receivedPath = r.URL.Path
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://127.0.0.1:1/leaked-path")
		m, err := New(context.Background(), Config{
			Version:      "dev",
			OTLPEndpoint: srv.URL,
			OTLPProtocol: "http/protobuf",
		})
		require.NoError(t, err)
		require.NoError(t, m.Shutdown(context.Background()))

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, "/v1/metrics", receivedPath)
	})

	t.Run("long labels are capped and nil ctx Shutdown does not panic", func(t *testing.T) {
		m, err := New(context.Background(), Config{Version: "dev"})
		require.NoError(t, err)
		longID := strings.Repeat("a", 500)
		m.RecordDBQuery(context.Background(), "dashboard", longID, time.Millisecond, nil)
		m.RecordTaskRun(context.Background(), longID, strings.Repeat("b", 500), "single", time.Millisecond, true, "")
		body := scrapeMetrics(t, m)
		assert.NotContains(t, body, strings.Repeat("a", 200))
		assert.NotContains(t, body, strings.Repeat("b", 200))
		assert.Contains(t, body, `dashboard_id="`+strings.Repeat("a", maxMetricLabelLen)+`"`)
		//nolint:staticcheck // intentionally testing nil context safety
		require.NotPanics(t, func() { _ = m.Shutdown(nil) })
	})
}
