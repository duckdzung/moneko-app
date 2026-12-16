// Package telemetry wires OpenTelemetry traces and metrics, trace-correlated
// JSON logs and HTTP instrumentation for the Moneko API.
//
// It is an adapter used only from cmd/moneko-api, the HTTP adapter and the
// PostgreSQL adapter. Domain and use-case packages must not import it.
//
// Nothing here records payloads, headers, SQL text or arguments, identity,
// amounts, notes or DSNs. Every label has a finite allowlist (see labels.go):
// route templates, a fixed method set, listed commands, operations and
// outcome codes. Any other value becomes "unknown", so neither a request nor
// a code change elsewhere can grow the label space.
//
// # Startup (cmd/moneko-api)
//
//	tel, err := telemetry.Setup(telemetry.Config{
//		ServiceName:    "moneko-api",
//		ServiceVersion: version,
//		OTLPEndpoint:   os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), // empty = no export
//		OTLPInsecure:   true, // loopback Collector without TLS
//	})
//	if err != nil {
//		return err // invalid configuration is a startup failure
//	}
//	tel.InstallGlobals() // optional: global providers and W3C trace propagation
//	defer func() {
//		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
//		defer cancel()
//		// A flush failure is logged; it is never a ledger failure.
//		if err := tel.Shutdown(shutdownCtx); err != nil {
//			tel.Logger().WarnContext(shutdownCtx, "telemetry shutdown failed",
//				"error_type", telemetry.ErrorTypeName(err))
//		}
//	}()
//	tel.Logger().InfoContext(ctx, "api started")
//
// Export runs in background SDK goroutines. Setup never contacts the
// Collector, and an unavailable Collector neither blocks nor changes a request;
// only Setup and Shutdown are synchronous.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	instrumentationScope = "moneko-app/backend"

	// DefaultServiceName is used when Config.ServiceName is empty.
	DefaultServiceName = "moneko-api"
	// DefaultExportInterval is the metric export interval when Config.ExportInterval is zero.
	DefaultExportInterval = 60 * time.Second
	// DefaultExportTimeout bounds one OTLP export attempt.
	DefaultExportTimeout = 10 * time.Second

	// Instrument names. Keep them stable: dashboards and evidence checks depend on them.
	metricHTTPDuration    = "http.server.request.duration" // seconds
	metricHTTPActive      = "http.server.active_requests"
	metricCommandOutcomes = "ledger.command.outcomes"
	metricCommandDuration = "ledger.command.duration" // seconds
	metricPoolConnections = "db.client.connection.count"
	metricPoolMax         = "db.client.connection.max"
	metricPoolWaitCount   = "db.client.connection.pending_requests.delta"
	metricPoolWaitTime    = "db.client.connection.wait_time" // seconds, delta per call
)

var histogramBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// Config configures Setup.
type Config struct {
	// ServiceName becomes service.name. Empty means DefaultServiceName.
	ServiceName string
	// ServiceVersion becomes service.version when set.
	ServiceVersion string
	// Environment becomes deployment.environment.name when set.
	Environment string
	// OTLPEndpoint is the OTLP gRPC target as host:port. Empty (the default)
	// disables export: signals are still produced in-process so logs stay
	// trace-correlated, but nothing leaves the process.
	OTLPEndpoint string
	// OTLPInsecure sends OTLP without TLS. Use only for a loopback Collector.
	// It is rejected without OTLPEndpoint.
	OTLPInsecure bool
	// ExportInterval is the metric export interval. Zero means DefaultExportInterval.
	ExportInterval time.Duration
	// LogLevel is the minimum slog level. Nil means slog.LevelInfo.
	LogLevel slog.Leveler
	// LogOutput receives JSON logs. Nil means os.Stdout.
	LogOutput io.Writer
}

func (c Config) validate() error {
	switch {
	case strings.TrimSpace(c.ServiceName) != c.ServiceName:
		return errors.New("telemetry: ServiceName must not have surrounding whitespace")
	case c.ExportInterval < 0:
		return errors.New("telemetry: ExportInterval must not be negative")
	case c.OTLPInsecure && c.OTLPEndpoint == "":
		return errors.New("telemetry: OTLPInsecure requires OTLPEndpoint")
	case c.OTLPEndpoint != "" && !isHostPort(c.OTLPEndpoint):
		return fmt.Errorf("telemetry: OTLPEndpoint must be host:port")
	}
	return nil
}

func isHostPort(s string) bool {
	host, port, err := net.SplitHostPort(s)
	n, errPort := strconv.Atoi(port)
	return err == nil && errPort == nil && host != "" && n > 0 && n <= 65535
}

// Telemetry owns the SDK providers, the logger and the instruments.
// All methods are safe for concurrent use. The zero value is not usable.
type Telemetry struct {
	logger *slog.Logger
	tracer trace.Tracer
	meter  metric.Meter

	commands *Commands

	traces  *sdktrace.TracerProvider
	metrics *sdkmetric.MeterProvider

	httpActive   metric.Int64UpDownCounter
	httpDuration metric.Float64Histogram

	poolConnections metric.Int64Gauge
	poolMax         metric.Int64Gauge
	poolWaitCount   metric.Int64Counter
	poolWaitTime    metric.Float64Histogram

	poolMu   sync.Mutex
	poolLast map[string]poolSnapshot

	shutdownOnce sync.Once
	shutdownErr  error
}

type poolSnapshot struct {
	waitCount    int64
	waitDuration time.Duration
}

// Setup builds the SDK from cfg. It fails only on invalid configuration or
// when an exporter cannot be constructed. It never contacts the Collector, so
// an unavailable Collector is not a startup error and cannot affect requests.
func Setup(cfg Config) (*Telemetry, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	traceOpts, metricOpts, err := exporterOptions(cfg)
	if err != nil {
		return nil, err
	}
	return newTelemetry(cfg, traceOpts, metricOpts)
}

// exporterOptions returns provider options. Without OTLPEndpoint both are
// empty and nothing is exported.
func exporterOptions(cfg Config) ([]sdktrace.TracerProviderOption, []sdkmetric.Option, error) {
	if cfg.OTLPEndpoint == "" {
		return nil, nil, nil
	}
	// Exporters get a context that outlives Setup: the gRPC clients tie their
	// connection lifetime to the context they are given. Creation is
	// non-blocking and does not dial, so an unavailable Collector is not an
	// error here.
	base := context.Background()
	traceOptsExporter := []otlptracegrpc.Option{
		otlptracegrpc.WithEndpoint(cfg.OTLPEndpoint),
		otlptracegrpc.WithTimeout(DefaultExportTimeout),
	}
	metricOptsExporter := []otlpmetricgrpc.Option{
		otlpmetricgrpc.WithEndpoint(cfg.OTLPEndpoint),
		otlpmetricgrpc.WithTimeout(DefaultExportTimeout),
	}
	if cfg.OTLPInsecure {
		traceOptsExporter = append(traceOptsExporter, otlptracegrpc.WithInsecure())
		metricOptsExporter = append(metricOptsExporter, otlpmetricgrpc.WithInsecure())
	}
	traceExp, err := otlptracegrpc.New(base, traceOptsExporter...)
	if err != nil {
		return nil, nil, fmt.Errorf("telemetry: trace exporter: %w", err)
	}
	metricExp, err := otlpmetricgrpc.New(base, metricOptsExporter...)
	if err != nil {
		return nil, nil, fmt.Errorf("telemetry: metric exporter: %w", err)
	}
	interval := cfg.ExportInterval
	if interval == 0 {
		interval = DefaultExportInterval
	}
	return []sdktrace.TracerProviderOption{sdktrace.WithBatcher(traceExp)},
		[]sdkmetric.Option{sdkmetric.WithReader(
			sdkmetric.NewPeriodicReader(metricExp, sdkmetric.WithInterval(interval)),
		)}, nil
}

// newTelemetry builds providers with the resource first and the caller's
// exporter options after it.
func newTelemetry(cfg Config, traceOpts []sdktrace.TracerProviderOption, metricOpts []sdkmetric.Option) (*Telemetry, error) {
	name := cfg.ServiceName
	if name == "" {
		name = DefaultServiceName
	}
	level := cfg.LogLevel
	if level == nil {
		level = slog.LevelInfo
	}
	out := cfg.LogOutput
	if out == nil {
		out = os.Stdout
	}
	res := resource.NewSchemaless(
		semconv.ServiceName(name),
		semconv.ServiceVersion(cfg.ServiceVersion),
		semconv.DeploymentEnvironmentName(cfg.Environment),
	)
	traceOpts = append([]sdktrace.TracerProviderOption{sdktrace.WithResource(res)}, traceOpts...)
	metricOpts = append([]sdkmetric.Option{sdkmetric.WithResource(res)}, metricOpts...)

	t := &Telemetry{poolLast: map[string]poolSnapshot{}}
	t.logger = slog.New(newHandler(out, level))
	t.traces = sdktrace.NewTracerProvider(traceOpts...)
	t.metrics = sdkmetric.NewMeterProvider(metricOpts...)
	t.tracer = t.traces.Tracer(instrumentationScope)
	t.meter = t.metrics.Meter(instrumentationScope, metric.WithInstrumentationVersion(cfg.ServiceVersion))

	var err error
	if t.httpActive, err = t.meter.Int64UpDownCounter(metricHTTPActive); err != nil {
		return nil, fmt.Errorf("telemetry: %s: %w", metricHTTPActive, err)
	}
	if t.httpDuration, err = t.meter.Float64Histogram(metricHTTPDuration,
		metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(histogramBuckets...)); err != nil {
		return nil, fmt.Errorf("telemetry: %s: %w", metricHTTPDuration, err)
	}
	if t.poolConnections, err = t.meter.Int64Gauge(metricPoolConnections); err != nil {
		return nil, fmt.Errorf("telemetry: %s: %w", metricPoolConnections, err)
	}
	if t.poolMax, err = t.meter.Int64Gauge(metricPoolMax); err != nil {
		return nil, fmt.Errorf("telemetry: %s: %w", metricPoolMax, err)
	}
	if t.poolWaitCount, err = t.meter.Int64Counter(metricPoolWaitCount,
		metric.WithUnit("{request}")); err != nil {
		return nil, fmt.Errorf("telemetry: %s: %w", metricPoolWaitCount, err)
	}
	if t.poolWaitTime, err = t.meter.Float64Histogram(metricPoolWaitTime,
		metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(histogramBuckets...)); err != nil {
		return nil, fmt.Errorf("telemetry: %s: %w", metricPoolWaitTime, err)
	}
	if err := t.initCommands(); err != nil {
		return nil, err
	}
	return t, nil
}

// InstallGlobals registers the providers as the process-wide OpenTelemetry
// defaults, installs W3C TraceContext propagation and routes SDK export errors
// to the JSON logger. Call it once at startup when other integrations (for
// example a GORM tracer) read the global providers.
func (t *Telemetry) InstallGlobals() {
	otel.SetTracerProvider(t.traces)
	otel.SetMeterProvider(t.metrics)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		// Static message and error type only: export errors can embed the
		// endpoint, headers or payload details.
		t.logger.Error("telemetry export failed", "error_type", ErrorTypeName(err))
	}))
}

// Logger returns the trace-correlated JSON logger. Pass the request context
// with the ...Context methods so trace_id and span_id are attached.
func (t *Telemetry) Logger() *slog.Logger { return t.logger }

// TracerProvider returns the configured trace provider.
func (t *Telemetry) TracerProvider() trace.TracerProvider { return t.traces }

// MeterProvider returns the configured meter provider.
func (t *Telemetry) MeterProvider() metric.MeterProvider { return t.metrics }

// Shutdown flushes pending traces and metrics and stops the background
// exporters within ctx's deadline. It is safe to call more than once; later
// calls return the first result. Export failures are reported as an error for
// the caller to log and must never be turned into a ledger failure.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	t.shutdownOnce.Do(func() {
		errTraces := t.traces.Shutdown(ctx)
		errMetrics := t.metrics.Shutdown(ctx)
		t.shutdownErr = errors.Join(errTraces, errMetrics)
	})
	return t.shutdownErr
}

// ErrorTypeName returns a log-safe, bounded name for an error's type. It never
// includes the error message, which may hold SQL arguments or personal data.
func ErrorTypeName(err error) string {
	if err == nil {
		return "none"
	}
	return fmt.Sprintf("%T", err)
}
