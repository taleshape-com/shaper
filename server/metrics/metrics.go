// SPDX-License-Identifier: MPL-2.0

package metrics

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/otlptranslator"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

const (
	// HTTP error reasons (bounded cardinality).
	ReasonPanic              = "panic"
	ReasonBadRequest         = "bad_request"
	ReasonInvalidRequest     = "invalid_request"
	ReasonInvalidSQL         = "invalid_sql"
	ReasonValidationError    = "validation_error"
	ReasonUnauthorized       = "unauthorized"
	ReasonInvalidCredentials = "invalid_credentials"
	ReasonInvalidToken       = "invalid_token"
	ReasonMissingToken       = "missing_token"
	ReasonInvalidAPIKey      = "invalid_api_key"
	ReasonMissingAPIKey      = "missing_api_key"
	ReasonForbidden          = "forbidden"
	ReasonPermissionDenied   = "permission_denied"
	ReasonFeatureDisabled    = "feature_disabled"
	ReasonNotFound           = "not_found"
	ReasonMethodNotAllowed   = "method_not_allowed"
	ReasonQueryTimeout       = "query_timeout"
	ReasonTimeout            = "timeout"
	ReasonConflict           = "conflict"
	ReasonBodyTooLarge       = "body_too_large"
	ReasonResultTooLarge     = "result_too_large"
	ReasonRateLimited        = "rate_limited"
	ReasonQuotaExceeded      = "quota_exceeded"
	ReasonQueryError         = "query_error"
	ReasonDBError            = "db_error"
	ReasonPDFError           = "pdf_error"
	ReasonDownloadError      = "download_error"
	ReasonStreamError        = "stream_error"
	ReasonNATSError          = "nats_error"
	ReasonClientCanceled     = "client_canceled"
	ReasonServiceUnavailable = "service_unavailable"
	ReasonInternalError      = "internal_error"

	// Task error reasons (bounded cardinality).
	TaskReasonSQLError        = "sql_error"
	TaskReasonValidationError = "validation_error"
	TaskReasonDBError         = "db_error"
	TaskReasonScheduleError   = "schedule_error"
	TaskReasonTimeout         = "timeout"
	TaskReasonCanceled        = "canceled"
	TaskReasonUnknown         = "task_error"

	tmpDashboardPrefix = "shaper-tmp."
)

var (
	httpDurationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}
	dbQueryBuckets      = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}
	taskDurationBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}
	snapshotBuckets     = []float64{1, 5, 10, 30, 60, 120, 300, 600, 1800, 3600}
)

// Config configures the unified OpenTelemetry + Prometheus metrics provider.
type Config struct {
	ServiceName string
	Version     string
	NodeID      string
	DataDir     string
	Logger      *slog.Logger

	// OTLP push settings. When empty, standard OTEL_EXPORTER_OTLP_* environment
	// variables are honored automatically.
	OTLPEndpoint string
	OTLPProtocol string        // "http/protobuf" (default) or "grpc"
	OTLPHeaders  string        // comma-separated "key=value" pairs
	OTLPInterval time.Duration // 0 uses OTEL_METRIC_EXPORT_INTERVAL or OTel default (60s)
	OTLPInsecure bool

	// StartTime overrides the process start timestamp (defaults to time.Now()).
	StartTime time.Time
}

// Metrics holds the OTel MeterProvider, Prometheus registry, and all Shaper instruments.
type Metrics struct {
	provider      *sdkmetric.MeterProvider
	registry      *prom.Registry
	handler       http.Handler
	otlpEnabled   bool
	otlpEndpoint  string
	otlpProtocol  string
	startTimeUnix float64
	diskPath      string
	version       string
	nodeID        string
	osVersion     string

	httpRequests        metric.Int64Counter
	httpRequestDuration metric.Float64Histogram
	httpRequestErrors   metric.Int64Counter

	dbQueryDuration metric.Float64Histogram

	taskRuns     metric.Int64Counter
	taskErrors   metric.Int64Counter
	taskDuration metric.Float64Histogram

	snapshotCount          metric.Int64Counter
	snapshotTotalDuration  metric.Float64Histogram
	snapshotSQLiteDuration metric.Float64Histogram
	snapshotDuckDBDuration metric.Float64Histogram

	callbackReg metric.Registration
}

var (
	defaultMetrics atomic.Pointer[Metrics]
	defaultInitMu  sync.Mutex
)

// Init initializes the global Metrics provider and sets the global OTel MeterProvider.
func Init(ctx context.Context, cfg Config) (*Metrics, error) {
	m, err := New(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defaultMetrics.Store(m)
	otel.SetMeterProvider(m.provider)
	if cfg.Logger != nil {
		metricsLogger := cfg.Logger.WithGroup("metrics")
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
			metricsLogger.Warn("OpenTelemetry metrics error", slog.Any("error", err))
		}))
	}
	return m, nil
}

// Default returns the active global Metrics instance, lazily creating a local
// Prometheus-only instance if Init has not been called yet (useful in tests).
func Default() *Metrics {
	if m := defaultMetrics.Load(); m != nil {
		return m
	}
	defaultInitMu.Lock()
	defer defaultInitMu.Unlock()
	if m := defaultMetrics.Load(); m != nil {
		return m
	}
	m, err := New(context.Background(), Config{
		ServiceName: "shaper",
		Version:     "dev",
	})
	if err != nil {
		return nil
	}
	defaultMetrics.Store(m)
	return m
}

// New creates an isolated Metrics instance backed by a dedicated Prometheus registry
// (without default Go runtime or process collectors) and an optional OTLP push reader.
func New(ctx context.Context, cfg Config) (*Metrics, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" {
		serviceName = "shaper"
	}
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = "dev"
	}
	startTime := cfg.StartTime
	if startTime.IsZero() {
		startTime = time.Now()
	}

	osVersion := detectOSVersion()

	resAttrs := []attribute.KeyValue{
		semconv.ServiceName(serviceName),
		semconv.ServiceVersion(version),
		semconv.HostArchKey.String(runtime.GOARCH),
	}
	if cfg.NodeID != "" {
		resAttrs = append(resAttrs, semconv.ServiceInstanceID(cfg.NodeID))
	}

	res, err := resource.New(
		ctx,
		resource.WithAttributes(resAttrs...),
		resource.WithOS(),
		resource.WithHost(),
		resource.WithFromEnv(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to build OpenTelemetry resource: %w", err)
	}

	// Dedicated Prometheus registry without default Go/process/promhttp collectors.
	reg := prom.NewRegistry()
	promExporter, err := otelprom.New(
		otelprom.WithRegisterer(reg),
		otelprom.WithoutScopeInfo(),
		otelprom.WithTranslationStrategy(otlptranslator.UnderscoreEscapingWithSuffixes),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Prometheus exporter: %w", err)
	}

	providerOpts := []sdkmetric.Option{
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(promExporter),
	}

	otlpReader, otlpEnabled, resolvedEndpoint, resolvedProtocol, err := buildOTLPReader(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if otlpEnabled && otlpReader != nil {
		providerOpts = append(providerOpts, sdkmetric.WithReader(otlpReader))
	}

	provider := sdkmetric.NewMeterProvider(providerOpts...)
	meter := provider.Meter("shaper")

	m := &Metrics{
		provider:      provider,
		registry:      reg,
		handler:       promhttp.HandlerFor(reg, promhttp.HandlerOpts{}),
		otlpEnabled:   otlpEnabled,
		otlpEndpoint:  resolvedEndpoint,
		otlpProtocol:  resolvedProtocol,
		startTimeUnix: float64(startTime.Unix()),
		diskPath:      resolveDiskMetricsPath(cfg.DataDir),
		version:       version,
		nodeID:        cfg.NodeID,
		osVersion:     osVersion,
	}

	if err := m.registerInstruments(meter); err != nil {
		_ = provider.Shutdown(ctx)
		return nil, err
	}

	if cfg.Logger != nil && otlpEnabled {
		cfg.Logger.WithGroup("metrics").Info(
			"OpenTelemetry OTLP metric push enabled",
			slog.String("endpoint", resolvedEndpoint),
			slog.String("protocol", resolvedProtocol),
		)
	}

	return m, nil
}

func (m *Metrics) registerInstruments(meter metric.Meter) error {
	var err error

	if m.httpRequests, err = meter.Int64Counter(
		"shaper.http.requests",
		metric.WithDescription("Total number of HTTP requests handled by Shaper"),
		metric.WithUnit("{request}"),
	); err != nil {
		return err
	}

	if m.httpRequestDuration, err = meter.Float64Histogram(
		"shaper.http.request.duration",
		metric.WithDescription("HTTP request duration in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(httpDurationBuckets...),
	); err != nil {
		return err
	}

	if m.httpRequestErrors, err = meter.Int64Counter(
		"shaper.http.request.errors",
		metric.WithDescription("Total number of HTTP request errors by route, status, and reason"),
		metric.WithUnit("{error}"),
	); err != nil {
		return err
	}

	if m.dbQueryDuration, err = meter.Float64Histogram(
		"shaper.db.query.duration",
		metric.WithDescription("Database query execution duration in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(dbQueryBuckets...),
	); err != nil {
		return err
	}

	if m.taskRuns, err = meter.Int64Counter(
		"shaper.task.runs",
		metric.WithDescription("Total number of task executions"),
		metric.WithUnit("{run}"),
	); err != nil {
		return err
	}

	if m.taskErrors, err = meter.Int64Counter(
		"shaper.task.errors",
		metric.WithDescription("Total number of failed task executions"),
		metric.WithUnit("{error}"),
	); err != nil {
		return err
	}

	if m.taskDuration, err = meter.Float64Histogram(
		"shaper.task.duration",
		metric.WithDescription("Task execution duration in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(taskDurationBuckets...),
	); err != nil {
		return err
	}

	if m.snapshotCount, err = meter.Int64Counter(
		"shaper.snapshot",
		metric.WithDescription("Total number of snapshots"),
		metric.WithUnit("{snapshot}"),
	); err != nil {
		return err
	}

	if m.snapshotTotalDuration, err = meter.Float64Histogram(
		"shaper.snapshot.duration.total",
		metric.WithDescription("Duration of snapshots in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(snapshotBuckets...),
	); err != nil {
		return err
	}

	if m.snapshotSQLiteDuration, err = meter.Float64Histogram(
		"shaper.snapshot.sqlite.duration",
		metric.WithDescription("Duration of SQLite snapshot in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(snapshotBuckets...),
	); err != nil {
		return err
	}

	if m.snapshotDuckDBDuration, err = meter.Float64Histogram(
		"shaper.snapshot.duckdb.duration",
		metric.WithDescription("Duration of DuckDB snapshot in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(snapshotBuckets...),
	); err != nil {
		return err
	}

	startTimeGauge, err := meter.Float64ObservableGauge(
		"shaper.start_time",
		metric.WithDescription("Unix timestamp when the Shaper process started (use changes() to detect restarts)"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return err
	}

	buildInfoGauge, err := meter.Int64ObservableGauge(
		"shaper.build.info",
		metric.WithDescription("Constant metric with value 1 carrying Shaper version, OS, architecture, and node ID"),
	)
	if err != nil {
		return err
	}

	diskSpaceGauge, err := meter.Float64ObservableGauge(
		"system.disk.space",
		metric.WithDescription("System disk space in bytes"),
		metric.WithUnit("By"),
	)
	if err != nil {
		return err
	}

	memoryGauge, err := meter.Float64ObservableGauge(
		"system.memory",
		metric.WithDescription("System memory usage in bytes"),
		metric.WithUnit("By"),
	)
	if err != nil {
		return err
	}

	cpuUsageGauge, err := meter.Float64ObservableGauge(
		"system.cpu.usage_percent",
		metric.WithDescription("Current CPU usage percentage"),
	)
	if err != nil {
		return err
	}

	buildInfoAttrs := []attribute.KeyValue{
		attribute.String("version", m.version),
		attribute.String("os", runtime.GOOS),
		attribute.String("os_version", m.osVersion),
		attribute.String("arch", runtime.GOARCH),
		attribute.String("node_id", m.nodeID),
	}

	m.callbackReg, err = meter.RegisterCallback(
		func(_ context.Context, o metric.Observer) error {
			o.ObserveFloat64(startTimeGauge, m.startTimeUnix)
			o.ObserveInt64(buildInfoGauge, 1, metric.WithAttributes(buildInfoAttrs...))

			if usage, err := disk.Usage(m.diskPath); err == nil {
				o.ObserveFloat64(diskSpaceGauge, float64(usage.Total), metric.WithAttributes(
					attribute.String("path", m.diskPath),
					attribute.String("type", "total"),
				))
				o.ObserveFloat64(diskSpaceGauge, float64(usage.Used), metric.WithAttributes(
					attribute.String("path", m.diskPath),
					attribute.String("type", "used"),
				))
			}

			if vmstat, err := mem.VirtualMemory(); err == nil {
				o.ObserveFloat64(memoryGauge, float64(vmstat.Total), metric.WithAttributes(attribute.String("type", "total")))
				o.ObserveFloat64(memoryGauge, float64(vmstat.Available), metric.WithAttributes(attribute.String("type", "available")))
				o.ObserveFloat64(memoryGauge, float64(vmstat.Used), metric.WithAttributes(attribute.String("type", "used")))
			}

			if cpuPercentage, err := cpu.Percent(0, false); err == nil && len(cpuPercentage) > 0 {
				o.ObserveFloat64(cpuUsageGauge, cpuPercentage[0])
			}
			return nil
		},
		startTimeGauge,
		buildInfoGauge,
		diskSpaceGauge,
		memoryGauge,
		cpuUsageGauge,
	)
	return err
}

func buildOTLPReader(ctx context.Context, cfg Config) (sdkmetric.Reader, bool, string, string, error) {
	endpoint := strings.TrimSpace(cfg.OTLPEndpoint)
	if endpoint == "" {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_METRICS_EXPORTER")), "none") {
			return nil, false, "", "", nil
		}
		if envEndpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")); envEndpoint != "" {
			endpoint = envEndpoint
		} else if envEndpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")); envEndpoint != "" {
			endpoint = envEndpoint
		}
	}
	if endpoint == "" {
		return nil, false, "", "", nil
	}

	protocol := strings.TrimSpace(cfg.OTLPProtocol)
	if protocol == "" {
		if envProto := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_METRICS_PROTOCOL")); envProto != "" {
			protocol = envProto
		} else if envProto := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")); envProto != "" {
			protocol = envProto
		} else {
			protocol = "http/protobuf"
		}
	}
	protocol = strings.ToLower(protocol)

	var headers map[string]string
	if strings.TrimSpace(cfg.OTLPHeaders) != "" {
		var err error
		headers, err = ParseOTLPHeaders(cfg.OTLPHeaders)
		if err != nil {
			return nil, false, "", "", fmt.Errorf("invalid OTLP metrics headers: %w", err)
		}
	}

	var exporter sdkmetric.Exporter
	var err error
	hasExplicitEndpoint := strings.TrimSpace(cfg.OTLPEndpoint) != ""

	switch protocol {
	case "http/protobuf", "http":
		protocol = "http/protobuf"
		var opts []otlpmetrichttp.Option
		if hasExplicitEndpoint {
			if strings.Contains(endpoint, "://") {
				u, parseErr := url.Parse(endpoint)
				if parseErr != nil || u.Host == "" {
					return nil, false, "", "", fmt.Errorf("invalid OTLP metrics endpoint URL %q", endpoint)
				}
				if u.Path == "" || u.Path == "/" {
					// Base URL without explicit path: keep default OTLP "/v1/metrics" path.
					opts = append(opts, otlpmetrichttp.WithEndpoint(u.Host))
					if strings.EqualFold(u.Scheme, "http") {
						opts = append(opts, otlpmetrichttp.WithInsecure())
					}
				} else {
					opts = append(opts, otlpmetrichttp.WithEndpointURL(endpoint))
				}
			} else {
				opts = append(opts, otlpmetrichttp.WithEndpoint(endpoint))
			}
		}
		if cfg.OTLPInsecure {
			opts = append(opts, otlpmetrichttp.WithInsecure())
		}
		if len(headers) > 0 {
			opts = append(opts, otlpmetrichttp.WithHeaders(headers))
		}
		exporter, err = otlpmetrichttp.New(ctx, opts...)
	case "grpc":
		var opts []otlpmetricgrpc.Option
		if hasExplicitEndpoint {
			if strings.Contains(endpoint, "://") {
				opts = append(opts, otlpmetricgrpc.WithEndpointURL(endpoint))
			} else {
				opts = append(opts, otlpmetricgrpc.WithEndpoint(endpoint))
			}
		}
		if cfg.OTLPInsecure {
			opts = append(opts, otlpmetricgrpc.WithInsecure())
		}
		if len(headers) > 0 {
			opts = append(opts, otlpmetricgrpc.WithHeaders(headers))
		}
		exporter, err = otlpmetricgrpc.New(ctx, opts...)
	default:
		return nil, false, "", "", fmt.Errorf("invalid OTLP metrics protocol %q: must be 'http/protobuf' or 'grpc'", protocol)
	}
	if err != nil {
		return nil, false, "", "", fmt.Errorf("failed to create OTLP metrics exporter (%s): %w", protocol, err)
	}

	var readerOpts []sdkmetric.PeriodicReaderOption
	if cfg.OTLPInterval > 0 {
		readerOpts = append(readerOpts, sdkmetric.WithInterval(cfg.OTLPInterval))
	}
	return sdkmetric.NewPeriodicReader(exporter, readerOpts...), true, endpoint, protocol, nil
}

// ParseOTLPHeaders parses comma-separated key=value OTLP header pairs.
func ParseOTLPHeaders(raw string) (map[string]string, error) {
	headers := make(map[string]string)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("malformed header entry %q (expected key=value)", entry)
		}
		k := strings.TrimSpace(parts[0])
		v := strings.TrimSpace(parts[1])
		if k == "" {
			return nil, fmt.Errorf("empty header key in %q", entry)
		}
		if decoded, err := url.QueryUnescape(v); err == nil {
			v = decoded
		}
		headers[k] = v
	}
	return headers, nil
}

func detectOSVersion() string {
	platform, _, platformVersion, err := host.PlatformInformation()
	if err != nil {
		return ""
	}
	platform = strings.TrimSpace(platform)
	platformVersion = strings.TrimSpace(platformVersion)
	if platform != "" && platformVersion != "" {
		return platform + " " + platformVersion
	}
	if platform != "" {
		return platform
	}
	return platformVersion
}

func resolveDiskMetricsPath(dataDir string) string {
	if runtime.GOOS != "windows" {
		return "/"
	}
	target := dataDir
	if target == "" {
		target = "."
	}
	if abs, err := filepath.Abs(target); err == nil {
		if vol := filepath.VolumeName(abs); vol != "" {
			return vol + string(os.PathSeparator)
		}
	}
	return `C:\`
}

// Handler returns the Prometheus /metrics HTTP handler for this Metrics instance.
func (m *Metrics) Handler() http.Handler {
	if m == nil || m.handler == nil {
		return http.NotFoundHandler()
	}
	return m.handler
}

// Handler returns the Prometheus /metrics HTTP handler for the default Metrics instance.
func Handler() http.Handler {
	return Default().Handler()
}

// OTLPEnabled reports whether OTLP metric pushing is active.
func (m *Metrics) OTLPEnabled() bool {
	return m != nil && m.otlpEnabled
}

// ForceFlush flushes any buffered metrics to all registered readers (including OTLP).
func (m *Metrics) ForceFlush(ctx context.Context) error {
	if m == nil || m.provider == nil {
		return nil
	}
	return m.provider.ForceFlush(ctx)
}

// Shutdown flushes pending metrics and closes all readers/exporters cleanly.
func (m *Metrics) Shutdown(ctx context.Context) error {
	if m == nil || m.provider == nil {
		return nil
	}
	err := m.provider.Shutdown(ctx)
	if m.callbackReg != nil {
		_ = m.callbackReg.Unregister()
	}
	return err
}

// NormalizeHTTPMethod bounds HTTP method label cardinality to standard verbs.
func NormalizeHTTPMethod(method string) string {
	switch method {
	case http.MethodGet,
		http.MethodPost,
		http.MethodPut,
		http.MethodDelete,
		http.MethodHead,
		http.MethodOptions,
		http.MethodPatch:
		return method
	default:
		return "OTHER"
	}
}

// NormalizeDashboardID bounds dashboard_id label cardinality by collapsing ephemeral
// temporary dashboards (shaper-tmp.*) into "temporary".
func NormalizeDashboardID(dashboardID string) string {
	if strings.HasPrefix(dashboardID, tmpDashboardPrefix) {
		return "temporary"
	}
	return dashboardID
}

// RecordHTTPRequest records HTTP request count, duration, and (on error) error reason.
func (m *Metrics) RecordHTTPRequest(ctx context.Context, method, route string, status int, duration time.Duration, errReason string) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	normMethod := NormalizeHTTPMethod(method)
	statusStr := strconv.Itoa(status)
	attrs := metric.WithAttributes(
		attribute.String("method", normMethod),
		attribute.String("route", route),
		attribute.String("status", statusStr),
	)
	m.httpRequests.Add(ctx, 1, attrs)
	m.httpRequestDuration.Record(ctx, duration.Seconds(), attrs)

	if status >= 400 || errReason != "" {
		reason := errReason
		if reason == "" {
			reason = DefaultReasonForHTTPStatus(status)
		}
		m.httpRequestErrors.Add(ctx, 1, metric.WithAttributes(
			attribute.String("method", normMethod),
			attribute.String("route", route),
			attribute.String("status", statusStr),
			attribute.String("reason", reason),
		))
	}
}

// RecordHTTPRequest records HTTP request metrics on the default Metrics instance.
func RecordHTTPRequest(ctx context.Context, method, route string, status int, duration time.Duration, errReason string) {
	Default().RecordHTTPRequest(ctx, method, route, status, duration, errReason)
}

// DefaultReasonForHTTPStatus maps an HTTP status code to a bounded error reason.
func DefaultReasonForHTTPStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return ReasonBadRequest
	case http.StatusUnauthorized:
		return ReasonUnauthorized
	case http.StatusForbidden:
		return ReasonForbidden
	case http.StatusNotFound:
		return ReasonNotFound
	case http.StatusMethodNotAllowed:
		return ReasonMethodNotAllowed
	case http.StatusRequestTimeout:
		return ReasonQueryTimeout
	case http.StatusConflict:
		return ReasonConflict
	case http.StatusRequestEntityTooLarge:
		return ReasonResultTooLarge
	case http.StatusTooManyRequests:
		return ReasonRateLimited
	case http.StatusServiceUnavailable:
		return ReasonServiceUnavailable
	default:
		if status >= 500 {
			return ReasonInternalError
		}
		return ReasonBadRequest
	}
}

// RecordDBQuery records database query duration with source, normalized dashboard_id, and status.
func (m *Metrics) RecordDBQuery(ctx context.Context, source, dashboardID string, duration time.Duration, err error) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	status := "ok"
	if err != nil {
		status = "error"
	}
	m.dbQueryDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("source", source),
		attribute.String("dashboard_id", NormalizeDashboardID(dashboardID)),
		attribute.String("status", status),
	))
}

// RecordDBQuery records database query duration on the default Metrics instance.
func RecordDBQuery(ctx context.Context, source, dashboardID string, duration time.Duration, err error) {
	Default().RecordDBQuery(ctx, source, dashboardID, duration, err)
}

// RecordTaskRun records execution count, duration, and (when failed) errors for a task.
func (m *Metrics) RecordTaskRun(ctx context.Context, taskID, taskName, runType string, duration time.Duration, success bool, errReason string) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	status := "success"
	if !success {
		status = "error"
	}
	attrs := metric.WithAttributes(
		attribute.String("task_id", taskID),
		attribute.String("task_name", taskName),
		attribute.String("run_type", runType),
		attribute.String("status", status),
	)
	m.taskRuns.Add(ctx, 1, attrs)
	m.taskDuration.Record(ctx, duration.Seconds(), attrs)

	if !success {
		reason := errReason
		if reason == "" {
			reason = TaskReasonUnknown
		}
		m.taskErrors.Add(ctx, 1, metric.WithAttributes(
			attribute.String("task_id", taskID),
			attribute.String("task_name", taskName),
			attribute.String("run_type", runType),
			attribute.String("reason", reason),
		))
	}
}

// RecordTaskRun records task execution metrics on the default Metrics instance.
func RecordTaskRun(ctx context.Context, taskID, taskName, runType string, duration time.Duration, success bool, errReason string) {
	Default().RecordTaskRun(ctx, taskID, taskName, runType, duration, success, errReason)
}

// RecordSnapshot records snapshot completion count and total duration.
func (m *Metrics) RecordSnapshot(ctx context.Context, success bool, totalDuration time.Duration) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	status := "failed"
	if success {
		status = "success"
	}
	m.snapshotTotalDuration.Record(ctx, totalDuration.Seconds())
	m.snapshotCount.Add(ctx, 1, metric.WithAttributes(attribute.String("status", status)))
}

// RecordSnapshot records snapshot metrics on the default Metrics instance.
func RecordSnapshot(ctx context.Context, success bool, totalDuration time.Duration) {
	Default().RecordSnapshot(ctx, success, totalDuration)
}

// RecordSnapshotSQLiteDuration records SQLite snapshot duration.
func (m *Metrics) RecordSnapshotSQLiteDuration(ctx context.Context, duration time.Duration) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.snapshotSQLiteDuration.Record(ctx, duration.Seconds())
}

// RecordSnapshotSQLiteDuration records SQLite snapshot duration on the default Metrics instance.
func RecordSnapshotSQLiteDuration(ctx context.Context, duration time.Duration) {
	Default().RecordSnapshotSQLiteDuration(ctx, duration)
}

// RecordSnapshotDuckDBDuration records DuckDB snapshot duration.
func (m *Metrics) RecordSnapshotDuckDBDuration(ctx context.Context, duration time.Duration) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.snapshotDuckDBDuration.Record(ctx, duration.Seconds())
}

// RecordSnapshotDuckDBDuration records DuckDB snapshot duration on the default Metrics instance.
func RecordSnapshotDuckDBDuration(ctx context.Context, duration time.Duration) {
	Default().RecordSnapshotDuckDBDuration(ctx, duration)
}
