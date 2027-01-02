// SPDX-License-Identifier: MPL-2.0

package metrics

import (
	"context"
	"errors"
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

	maxMetricLabelLen      = 128
	maxOTLPResponseBytes   = 64 * 1024
	cpuSampleCacheDuration = time.Second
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

	cpuMu          sync.Mutex
	lastCPUSample  time.Time
	lastCPUPercent float64
	hasCPUSample   bool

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
	m, err := newMetrics(ctx, cfg, true)
	if err != nil {
		return nil, err
	}
	defaultInitMu.Lock()
	prev := defaultMetrics.Swap(m)
	defaultInitMu.Unlock()

	if prev != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = prev.Shutdown(shutCtx)
		cancel()
	}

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
	m, err := newMetrics(context.Background(), Config{
		ServiceName: "shaper",
		Version:     "dev",
	}, false)
	if err != nil {
		return nil
	}
	defaultMetrics.Store(m)
	return m
}

// New creates an isolated Metrics instance backed by a dedicated Prometheus registry
// (without default Go runtime or process collectors) and an optional OTLP push reader.
func New(ctx context.Context, cfg Config) (*Metrics, error) {
	return newMetrics(ctx, cfg, true)
}

func newMetrics(ctx context.Context, cfg Config, allowOTLP bool) (*Metrics, error) {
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
		resource.WithOSType(),
		resource.WithHost(),
		resource.WithFromEnv(),
	)
	if err != nil {
		if res != nil && (errors.Is(err, resource.ErrPartialResource) || errors.Is(err, resource.ErrSchemaURLConflict)) {
			if cfg.Logger != nil {
				cfg.Logger.WithGroup("metrics").Warn("Partial OpenTelemetry resource detected", slog.Any("error", err))
			}
		} else {
			return nil, fmt.Errorf("failed to build OpenTelemetry resource: %w", err)
		}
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

	var (
		otlpEnabled      bool
		resolvedEndpoint string
		resolvedProtocol string
	)
	if allowOTLP {
		var otlpReader sdkmetric.Reader
		otlpReader, otlpEnabled, resolvedEndpoint, resolvedProtocol, err = buildOTLPReader(ctx, cfg)
		if err != nil {
			return nil, err
		}
		if otlpEnabled && otlpReader != nil {
			providerOpts = append(providerOpts, sdkmetric.WithReader(otlpReader))
		}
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
			slog.String("endpoint", sanitizeEndpointForLog(resolvedEndpoint)),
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
		func(cbCtx context.Context, o metric.Observer) error {
			o.ObserveFloat64(startTimeGauge, m.startTimeUnix)
			o.ObserveInt64(buildInfoGauge, 1, metric.WithAttributes(buildInfoAttrs...))

			if usage, err := disk.UsageWithContext(cbCtx, m.diskPath); err == nil {
				o.ObserveFloat64(diskSpaceGauge, float64(usage.Total), metric.WithAttributes(
					attribute.String("path", m.diskPath),
					attribute.String("type", "total"),
				))
				o.ObserveFloat64(diskSpaceGauge, float64(usage.Used), metric.WithAttributes(
					attribute.String("path", m.diskPath),
					attribute.String("type", "used"),
				))
			}

			if vmstat, err := mem.VirtualMemoryWithContext(cbCtx); err == nil {
				o.ObserveFloat64(memoryGauge, float64(vmstat.Total), metric.WithAttributes(attribute.String("type", "total")))
				o.ObserveFloat64(memoryGauge, float64(vmstat.Available), metric.WithAttributes(attribute.String("type", "available")))
				o.ObserveFloat64(memoryGauge, float64(vmstat.Used), metric.WithAttributes(attribute.String("type", "used")))
			}

			if pct, ok := m.sampleCPUPercent(cbCtx); ok {
				o.ObserveFloat64(cpuUsageGauge, pct)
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

// sampleCPUPercent caches CPU percentage over a short window so concurrent
// Prometheus scrapes and OTLP periodic pushes do not reset each other's
// gopsutil delta baseline to near-zero intervals.
func (m *Metrics) sampleCPUPercent(ctx context.Context) (float64, bool) {
	m.cpuMu.Lock()
	defer m.cpuMu.Unlock()

	now := time.Now()
	if m.hasCPUSample && now.Sub(m.lastCPUSample) < cpuSampleCacheDuration {
		return m.lastCPUPercent, true
	}
	pcts, err := cpu.PercentWithContext(ctx, 0, false)
	if err != nil || len(pcts) == 0 {
		if m.hasCPUSample {
			return m.lastCPUPercent, true
		}
		return 0, false
	}
	m.lastCPUPercent = pcts[0]
	m.lastCPUSample = now
	m.hasCPUSample = true
	return m.lastCPUPercent, true
}

// ValidateOTLPEndpoint validates an explicit OTLP endpoint string and returns a
// normalized URL ready for otlpmetrichttp.WithEndpointURL or otlpmetricgrpc.WithEndpointURL.
func ValidateOTLPEndpoint(endpoint, protocol string, insecure bool) (string, error) {
	trimmed := strings.TrimSpace(endpoint)
	if trimmed == "" {
		return "", nil
	}
	normProto := strings.ToLower(strings.TrimSpace(protocol))
	if normProto == "" || normProto == "http" {
		normProto = "http/protobuf"
	}

	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("invalid OTLP metrics endpoint URL %q", sanitizeEndpointForLog(trimmed))
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return "", fmt.Errorf("invalid OTLP metrics endpoint scheme %q: must be 'http' or 'https'", u.Scheme)
		}
		u.Scheme = scheme
		if normProto == "http/protobuf" && (u.Path == "" || u.Path == "/") {
			u.Path = "/v1/metrics"
		}
		return u.String(), nil
	}

	// Bare host[:port] without scheme.
	if strings.ContainsAny(trimmed, "/?#\\ \t\r\n") {
		return "", fmt.Errorf("invalid OTLP metrics endpoint %q: specify full URL with http:// or https:// when including a path", sanitizeEndpointForLog(trimmed))
	}
	scheme := "https"
	if insecure {
		scheme = "http"
	}
	candidate := scheme + "://" + trimmed
	u, err := url.Parse(candidate)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid OTLP metrics endpoint %q", sanitizeEndpointForLog(trimmed))
	}
	if normProto == "http/protobuf" {
		u.Path = "/v1/metrics"
	}
	return u.String(), nil
}

func sanitizeEndpointForLog(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parseTarget := trimmed
	hasScheme := strings.Contains(trimmed, "://")
	if !hasScheme {
		parseTarget = "https://" + trimmed
	}
	u, err := url.Parse(parseTarget)
	if err != nil || u.Host == "" {
		return "[invalid-endpoint]"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	if !hasScheme {
		return u.Host + u.Path
	}
	return u.String()
}

func buildOTLPReader(ctx context.Context, cfg Config) (sdkmetric.Reader, bool, string, string, error) {
	explicitEndpoint := strings.TrimSpace(cfg.OTLPEndpoint)
	endpoint := explicitEndpoint
	useEnvDefault := false

	if endpoint == "" {
		exporterEnv := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_METRICS_EXPORTER")))
		if exporterEnv == "none" {
			return nil, false, "", "", nil
		}
		if envEndpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")); envEndpoint != "" {
			endpoint = envEndpoint
		} else if envEndpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")); envEndpoint != "" {
			endpoint = envEndpoint
		} else if exporterEnv == "otlp" {
			useEnvDefault = true
		}
	}
	if endpoint == "" && !useEnvDefault {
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
	switch protocol {
	case "http/protobuf", "http":
		protocol = "http/protobuf"
	case "grpc":
		// valid
	default:
		return nil, false, "", "", fmt.Errorf("invalid OTLP metrics protocol %q: must be 'http/protobuf' or 'grpc'", protocol)
	}

	var headers map[string]string
	if strings.TrimSpace(cfg.OTLPHeaders) != "" {
		var err error
		headers, err = ParseOTLPHeaders(cfg.OTLPHeaders)
		if err != nil {
			return nil, false, "", "", fmt.Errorf("invalid OTLP metrics headers: %w", err)
		}
	}

	var normalizedExplicitURL string
	if explicitEndpoint != "" {
		var err error
		normalizedExplicitURL, err = ValidateOTLPEndpoint(explicitEndpoint, protocol, cfg.OTLPInsecure)
		if err != nil {
			return nil, false, "", "", err
		}
	} else if endpoint != "" {
		// Validate env-configured endpoint scheme as well to prevent silent plaintext downgrade.
		if _, err := ValidateOTLPEndpoint(endpoint, protocol, cfg.OTLPInsecure); err != nil {
			return nil, false, "", "", err
		}
	}

	var exporter sdkmetric.Exporter
	var err error

	switch protocol {
	case "http/protobuf":
		opts := []otlpmetrichttp.Option{
			otlpmetrichttp.WithMaxResponseSize(maxOTLPResponseBytes),
		}
		if normalizedExplicitURL != "" {
			// Passing a fully normalized URL via WithEndpointURL atomically overrides
			// Endpoint, URLPath, and Insecure against any OTEL_EXPORTER_OTLP_* env vars.
			opts = append(opts, otlpmetrichttp.WithEndpointURL(normalizedExplicitURL))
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
		if normalizedExplicitURL != "" {
			opts = append(opts, otlpmetricgrpc.WithEndpointURL(normalizedExplicitURL))
		}
		if cfg.OTLPInsecure {
			opts = append(opts, otlpmetricgrpc.WithInsecure())
		}
		if len(headers) > 0 {
			opts = append(opts, otlpmetricgrpc.WithHeaders(headers))
		}
		exporter, err = otlpmetricgrpc.New(ctx, opts...)
	}
	if err != nil {
		return nil, false, "", "", fmt.Errorf("failed to create OTLP metrics exporter (%s): %w", protocol, err)
	}

	var readerOpts []sdkmetric.PeriodicReaderOption
	if cfg.OTLPInterval > 0 {
		readerOpts = append(readerOpts, sdkmetric.WithInterval(cfg.OTLPInterval))
	}
	loggedEndpoint := endpoint
	if loggedEndpoint == "" {
		if protocol == "grpc" {
			loggedEndpoint = "localhost:4317"
		} else {
			loggedEndpoint = "http://localhost:4318/v1/metrics"
		}
	}
	return sdkmetric.NewPeriodicReader(exporter, readerOpts...), true, loggedEndpoint, protocol, nil
}

func isValidHeaderKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		// RFC 7230 tchar
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 && c != '\t' || c == 0x7f {
			return true
		}
	}
	return false
}

// ParseOTLPHeaders parses comma-separated key=value OTLP header pairs.
// Error messages intentionally omit raw entry text to avoid leaking credentials.
func ParseOTLPHeaders(raw string) (map[string]string, error) {
	headers := make(map[string]string)
	for i, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("malformed header entry #%d (expected key=value)", i+1)
		}
		k := strings.TrimSpace(parts[0])
		v := strings.TrimSpace(parts[1])
		if k == "" {
			return nil, fmt.Errorf("empty header key in entry #%d", i+1)
		}
		if !isValidHeaderKey(k) {
			return nil, fmt.Errorf("invalid header key in entry #%d", i+1)
		}
		if hasControlChars(v) {
			return nil, fmt.Errorf("invalid control characters in header value for entry #%d", i+1)
		}
		decoded, err := url.PathUnescape(v)
		if err != nil {
			return nil, fmt.Errorf("invalid percent-encoding in header value for entry #%d", i+1)
		}
		if hasControlChars(decoded) {
			return nil, fmt.Errorf("invalid control characters in decoded header value for entry #%d", i+1)
		}
		headers[k] = decoded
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

func truncateLabel(v string) string {
	if len(v) <= maxMetricLabelLen {
		return v
	}
	return v[:maxMetricLabelLen]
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
	if ctx == nil {
		ctx = context.Background()
	}
	return m.provider.ForceFlush(ctx)
}

// Shutdown flushes pending metrics and closes all readers/exporters cleanly.
func (m *Metrics) Shutdown(ctx context.Context) error {
	if m == nil || m.provider == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	defaultMetrics.CompareAndSwap(m, nil)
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

// NormalizeDashboardID bounds dashboard_id label cardinality and length by collapsing
// ephemeral temporary dashboards (shaper-tmp.*) into "temporary".
func NormalizeDashboardID(dashboardID string) string {
	if strings.HasPrefix(dashboardID, tmpDashboardPrefix) {
		return "temporary"
	}
	return truncateLabel(dashboardID)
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
	normID := truncateLabel(taskID)
	normName := truncateLabel(taskName)
	attrs := metric.WithAttributes(
		attribute.String("task_id", normID),
		attribute.String("task_name", normName),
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
			attribute.String("task_id", normID),
			attribute.String("task_name", normName),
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
