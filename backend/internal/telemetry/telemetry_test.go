package telemetry

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// testRig is a Telemetry with in-memory exporters, so tests assert the exact
// exported signals instead of trusting configuration.
type testRig struct {
	*Telemetry
	logs  *bytes.Buffer
	spans *tracetest.SpanRecorder
	stats *sdkmetric.ManualReader
}

func newTestRig(t *testing.T) *testRig {
	t.Helper()
	rig := &testRig{
		logs:  &bytes.Buffer{},
		spans: tracetest.NewSpanRecorder(),
		stats: sdkmetric.NewManualReader(),
	}
	tel, err := newTelemetry(Config{ServiceName: "moneko-api-test", LogOutput: rig.logs},
		[]sdktrace.TracerProviderOption{sdktrace.WithSpanProcessor(rig.spans)},
		[]sdkmetric.Option{sdkmetric.WithReader(rig.stats)})
	if err != nil {
		t.Fatalf("newTelemetry: %v", err)
	}
	rig.Telemetry = tel
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := tel.Shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	return rig
}

func parseLogs(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func collect(t *testing.T, r *testRig) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.stats.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	return rm
}

func findMetric(t *testing.T, rm metricdata.ResourceMetrics, name string) metricdata.Metrics {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m
			}
		}
	}
	t.Fatalf("metric %q not collected", name)
	return metricdata.Metrics{}
}

// attributeKeys lists every attribute key exported by every instrument.
func attributeKeys(rm metricdata.ResourceMetrics) map[string]int {
	keys := map[string]int{}
	add := func(set attribute.Set) {
		for _, kv := range set.ToSlice() {
			keys[string(kv.Key)]++
		}
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					add(dp.Attributes)
				}
			case metricdata.Sum[float64]:
				for _, dp := range d.DataPoints {
					add(dp.Attributes)
				}
			case metricdata.Gauge[int64]:
				for _, dp := range d.DataPoints {
					add(dp.Attributes)
				}
			case metricdata.Gauge[float64]:
				for _, dp := range d.DataPoints {
					add(dp.Attributes)
				}
			case metricdata.Histogram[int64]:
				for _, dp := range d.DataPoints {
					add(dp.Attributes)
				}
			case metricdata.Histogram[float64]:
				for _, dp := range d.DataPoints {
					add(dp.Attributes)
				}
			}
		}
	}
	return keys
}

func attrMap(set attribute.Set) map[string]string {
	m := map[string]string{}
	for _, kv := range set.ToSlice() {
		m[string(kv.Key)] = kv.Value.Emit()
	}
	return m
}

// traceID and spanID return plain strings; the SDK's String results are
// compared as interface values in JSON maps otherwise.
func traceID(sc oteltrace.SpanContext) string { return sc.TraceID().String() }
func spanID(sc oteltrace.SpanContext) string  { return sc.SpanID().String() }

func newGin(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	return gin.New()
}

const secret = "SECRET-DO-NOT-EXPORT"

// secretRequest carries sensitive-looking input on every channel that must
// never reach telemetry.
func secretRequest(t *testing.T, method, target string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(`{"note":"`+secret+`"}`))
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Cookie", "session="+secret)
	req.Header.Set("Traceparent", "00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01")
	return req
}

func TestSetupRejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"endpoint without port", Config{OTLPEndpoint: "localhost", OTLPInsecure: true}},
		{"endpoint with path", Config{OTLPEndpoint: "localhost:4317/v1", OTLPInsecure: true}},
		{"insecure without endpoint", Config{OTLPInsecure: true}},
		{"negative interval", Config{ExportInterval: -time.Second}},
		{"blank-padded service name", Config{ServiceName: " moneko-api"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Setup(tc.cfg)
			if err == nil {
				t.Fatal("Setup succeeded, want configuration error")
			}
		})
	}
}

func TestSetupDefaultsToNoExport(t *testing.T) {
	logs := &bytes.Buffer{}
	tel, err := Setup(Config{LogOutput: logs})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	if err := tel.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v, want the first result (nil)", err)
	}
	if logs.Len() != 0 {
		t.Fatalf("unexpected startup logs: %s", logs.String())
	}
}

func TestUnreachableCollectorDoesNotAffectRequests(t *testing.T) {
	// Port 1 on loopback is closed, so every export fails.
	start := time.Now()
	logs := &bytes.Buffer{}
	tel, err := Setup(Config{
		ServiceName:  "moneko-api",
		OTLPEndpoint: "127.0.0.1:1",
		OTLPInsecure: true,
		LogOutput:    logs,
	})
	if err != nil {
		t.Fatalf("Setup must not contact the Collector: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Setup blocked %s on an unavailable Collector", elapsed)
	}

	engine := newGin(t)
	engine.Use(tel.GinMiddleware())
	engine.POST("/api/v1/ledger/commands", func(c *gin.Context) {
		c.String(http.StatusCreated, secret)
	})
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, secretRequest(t, http.MethodPost, "/api/v1/ledger/commands"))
	if rec.Code != http.StatusCreated || rec.Body.String() != secret {
		t.Fatalf("ledger response changed by exporter state: %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(RequestIDHeader); len(got) != 32 {
		t.Fatalf("X-Request-Id = %q, want 32 hex chars", got)
	}
	if strings.Contains(logs.String(), secret) {
		t.Fatalf("response body leaked into logs:\n%s", logs.String())
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	// The result is reported, not hidden; the caller decides to log it.
	_ = tel.Shutdown(shutdownCtx)
}

// TestInstallGlobalsErrorHandlerIsSanitized sends an error carrying a sentinel
// through the globally installed OpenTelemetry error handler, as the SDK does
// on export failure.
func TestInstallGlobalsErrorHandlerIsSanitized(t *testing.T) {
	prevTracer := otel.GetTracerProvider()
	prevMeter := otel.GetMeterProvider()
	prevProp := otel.GetTextMapPropagator()
	prevHandler := otel.GetErrorHandler()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTracer)
		otel.SetMeterProvider(prevMeter)
		otel.SetTextMapPropagator(prevProp)
		otel.SetErrorHandler(prevHandler)
	})

	rig := newTestRig(t)
	rig.InstallGlobals()

	// The SDK reports export failures through the global error handler.
	otel.GetErrorHandler().Handle(fmt.Errorf("export to %s failed: %w", secret, errors.New(secret)))

	logs := parseLogs(t, rig.logs)
	if len(logs) != 1 {
		t.Fatalf("got %d log lines, want 1:\n%s", len(logs), rig.logs.String())
	}
	line := logs[0]
	if line["msg"] != "telemetry export failed" || line["level"] != "ERROR" || line["error_type"] != "*fmt.wrapError" {
		t.Errorf("log = %v", line)
	}
	for key := range line {
		switch key {
		case "time", "level", "msg", "error_type":
		default:
			t.Errorf("unexpected log key %q", key)
		}
	}
	if strings.Contains(rig.logs.String(), secret) {
		t.Fatalf("export error text leaked into logs:\n%s", rig.logs.String())
	}
}

func TestLoggerCorrelatesTraceAndRedacts(t *testing.T) {
	rig := newTestRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx, span := rig.tracer.Start(ctx, "unit")
	rig.Logger().
		With("ledger_id", secret).
		WithGroup("request").
		With("body", secret).
		InfoContext(ctx, "ledger command",
			"sql", secret, "amount_vnd", secret, "error_type", ErrorTypeName(errors.New(secret)), "command", "transaction.save")
	rig.Logger().WarnContext(context.Background(), "no active span")
	span.End()

	logs := parseLogs(t, rig.logs)
	if len(logs) != 2 {
		t.Fatalf("got %d log lines, want 2:\n%s", len(logs), rig.logs.String())
	}
	first := logs[0]
	if first["trace_id"] != traceID(span.SpanContext()) || first["span_id"] != spanID(span.SpanContext()) {
		t.Fatalf("log is not correlated with the span %s/%s: %v", traceID(span.SpanContext()), spanID(span.SpanContext()), first)
	}
	if first["level"] != "INFO" || first["msg"] != "ledger command" {
		t.Fatalf("unexpected level/message: %v", first)
	}
	for key, want := range map[string]any{
		"ledger_id": redactedValue,
	} {
		if first[key] != want {
			t.Errorf("%s = %v, want %v", key, first[key], want)
		}
	}
	// Attributes bound after WithGroup are nested inside the group.
	request, ok := first["request"].(map[string]any)
	if !ok {
		t.Fatalf("request group missing: %v", first)
	}
	// Everything bound or passed after WithGroup sits in that group.
	for key, want := range map[string]any{
		"sql": redactedValue, "body": redactedValue, "amount_vnd": redactedValue,
		"command": "transaction.save", "error_type": "*errors.errorString",
	} {
		if request[key] != want {
			t.Errorf("request.%s = %v, want %v", key, request[key], want)
		}
	}
	if _, ok := logs[1]["trace_id"]; ok {
		t.Errorf("trace_id added without a span: %v", logs[1])
	}
	if strings.Contains(rig.logs.String(), secret) {
		t.Fatalf("sensitive value leaked into logs:\n%s", rig.logs.String())
	}
	// Bound and call attributes of the same group form one JSON object.
	if got := strings.Count(rig.logs.String(), `"request":{`); got != 1 {
		t.Errorf("request group emitted %d times, want 1:\n%s", got, rig.logs.String())
	}
}

func TestGinMiddleware(t *testing.T) {
	cases := []struct {
		name        string
		method      string
		target      string
		register    func(*gin.Engine)
		handler     gin.HandlerFunc
		wantStatus  int
		wantRoute   string
		wantMethod  string
		wantOutcome string
		wantLevel   string
		wantSpanErr bool
	}{
		{
			name: "success", method: http.MethodPost, target: "/api/v1/ledger/commands?" + secret,
			handler: func(c *gin.Context) {
				if CommandFromContext(c.Request.Context()) != nil {
					t.Error("no command started for this request")
				}
				c.Status(http.StatusCreated)
			},
			wantStatus: http.StatusCreated, wantRoute: "/api/v1/ledger/commands", wantMethod: "POST",
			wantOutcome: OutcomeOK, wantLevel: "INFO",
		},
		{
			name: "unmatched route keeps query out", method: "GET", target: "/api/v1/users/" + secret,
			handler:    nil,
			wantStatus: http.StatusNotFound, wantRoute: unmatchedRoute, wantMethod: "GET",
			wantOutcome: unmatchedOutcome, wantLevel: "WARN", wantSpanErr: true,
		},
		{
			name: "unknown method is bounded", method: "PROPFIND", target: "/api/v1/ledger/commands",
			handler:    nil,
			wantStatus: http.StatusNotFound, wantRoute: unmatchedRoute, wantMethod: otherMethod,
			wantOutcome: unmatchedOutcome, wantLevel: "WARN", wantSpanErr: true,
		},
		{
			name: "business rejection classified by handler", method: http.MethodPost, target: "/api/v1/ledger/commands",
			handler: func(c *gin.Context) {
				SetOutcome(c, OutcomeConflict)
				c.String(http.StatusConflict, secret)
			},
			wantStatus: http.StatusConflict, wantRoute: "/api/v1/ledger/commands", wantMethod: "POST",
			wantOutcome: OutcomeConflict, wantLevel: "WARN", wantSpanErr: true,
		},
		{
			name: "invalid outcome code is bounded", method: http.MethodPost, target: "/api/v1/ledger/commands",
			handler: func(c *gin.Context) {
				SetOutcome(c, secret)
				c.Status(http.StatusBadRequest)
			},
			wantStatus: http.StatusBadRequest, wantRoute: "/api/v1/ledger/commands", wantMethod: "POST",
			wantOutcome: unknownLabel, wantLevel: "WARN", wantSpanErr: true,
		},
		{
			name: "unclassified server failure", method: http.MethodGet, target: "/api/v1/ledger",
			handler: func(c *gin.Context) {
				c.String(http.StatusInternalServerError, secret)
			},
			wantStatus: http.StatusInternalServerError, wantRoute: "/api/v1/ledger", wantMethod: "GET",
			wantOutcome: unmatchedOutcome, wantLevel: "ERROR", wantSpanErr: true,
		},
		{
			name: "panic after response keeps the status sent", method: http.MethodGet, target: "/api/v1/ledger",
			handler: func(c *gin.Context) {
				c.String(http.StatusOK, "partial")
				panic(errors.New(secret))
			},
			wantStatus: http.StatusOK, wantRoute: "/api/v1/ledger", wantMethod: "GET",
			wantOutcome: unmatchedOutcome, wantLevel: "ERROR", wantSpanErr: true,
		},
		{
			name: "panic becomes 500 without its value", method: http.MethodGet, target: "/api/v1/ledger",
			handler: func(c *gin.Context) {
				panic(errors.New("pq: " + secret))
			},
			wantStatus: http.StatusInternalServerError, wantRoute: "/api/v1/ledger", wantMethod: "GET",
			wantOutcome: unmatchedOutcome, wantLevel: "ERROR", wantSpanErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newTestRig(t)
			engine := newGin(t)
			engine.Use(rig.GinMiddleware())
			if tc.handler != nil {
				engine.Handle(tc.method, tc.wantRoute, tc.handler)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, secretRequest(t, tc.method, tc.target))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}

			logs := parseLogs(t, rig.logs)
			if len(logs) != 1 {
				t.Fatalf("got %d log lines, want exactly one per request:\n%s", len(logs), rig.logs.String())
			}
			log := logs[0]
			wantKeys := []string{"time", "level", "msg", "event", "request_id", "method", "route", "status", "duration_ms", "outcome", "trace_id", "span_id"}
			if len(log) != len(wantKeys) {
				t.Errorf("log has %d keys, want %d: %v", len(log), len(wantKeys), log)
			}
			for key, want := range map[string]any{
				"msg": "http.request", "event": "http.request", "method": tc.wantMethod, "route": tc.wantRoute,
				"status": float64(tc.wantStatus), "outcome": tc.wantOutcome, "level": tc.wantLevel,
			} {
				if log[key] != want {
					t.Errorf("%s = %v, want %v", key, log[key], want)
				}
			}
			if strings.Contains(rig.logs.String(), secret) {
				t.Fatalf("request data leaked into logs:\n%s", rig.logs.String())
			}

			spans := rig.spans.Ended()
			if len(spans) != 1 {
				t.Fatalf("got %d spans, want 1", len(spans))
			}
			span := spans[0]
			if span.Name() != tc.wantMethod+" "+tc.wantRoute {
				t.Errorf("span name = %q", span.Name())
			}
			// The inbound Traceparent is honored so a client trace continues.
			if span.Parent().TraceID().String() != "0102030405060708090a0b0c0d0e0f10" {
				t.Errorf("inbound trace context not linked: parent %s", span.Parent().TraceID())
			}
			if log["trace_id"] != traceID(span.SpanContext()) || log["span_id"] != spanID(span.SpanContext()) {
				t.Errorf("log and span are not correlated: %v", log)
			}
			if got := span.Status().Code == codes.Error; got != tc.wantSpanErr {
				t.Errorf("span error = %v, want %v", got, tc.wantSpanErr)
			}
			allowedSpan := map[string]bool{
				"http.request.method": true, "http.route": true, "http.response.status_code": true, "error.type": true,
			}
			for _, kv := range span.Attributes() {
				if !allowedSpan[string(kv.Key)] {
					t.Errorf("unexpected span attribute %s", kv.Key)
				}
			}
			for _, e := range span.Events() {
				if e.Name != "panic" || len(e.Attributes) != 1 || e.Attributes[0].Key != "exception.type" {
					t.Errorf("unexpected span event %+v", e)
				}
			}

			rm := collect(t, rig)
			for key := range attributeKeys(rm) {
				if !allowedSpan[key] {
					t.Errorf("unexpected metric attribute %q", key)
				}
			}
			dp := findMetric(t, rm, metricHTTPDuration).Data.(metricdata.Histogram[float64]).DataPoints
			if len(dp) != 1 || dp[0].Count != 1 {
				t.Fatalf("duration points = %+v, want one request", dp)
			}
			wantAttrs := map[string]string{
				"http.request.method": tc.wantMethod, "http.route": tc.wantRoute,
				"http.response.status_code": fmt.Sprint(tc.wantStatus),
			}
			if tc.wantSpanErr {
				wantAttrs["error.type"] = tc.wantOutcome
			}
			if got := attrMap(dp[0].Attributes); fmt.Sprint(got) != fmt.Sprint(wantAttrs) {
				t.Errorf("duration attrs = %v, want %v", got, wantAttrs)
			}
			active := findMetric(t, rm, metricHTTPActive).Data.(metricdata.Sum[int64]).DataPoints
			if len(active) != 1 || active[0].Value != 0 {
				t.Errorf("active requests after response = %+v, want 0", active)
			}
		})
	}
}

func TestGinMiddlewareUsesCommandOutcome(t *testing.T) {
	rig := newTestRig(t)
	engine := newGin(t)
	engine.Use(rig.GinMiddleware())
	engine.POST("/api/v1/ledger/commands", func(c *gin.Context) {
		ctx, cmd := rig.Commands().Start(c.Request.Context(), "transaction.save")
		c.Request = c.Request.WithContext(ctx)
		cmd.End(OutcomeConflict) // no SetOutcome call
		c.Status(http.StatusConflict)
	})
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, secretRequest(t, http.MethodPost, "/api/v1/ledger/commands"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d", rec.Code)
	}
	logs := parseLogs(t, rig.logs)
	if len(logs) != 1 || logs[0]["outcome"] != OutcomeConflict {
		t.Fatalf("request log = %v", logs)
	}
	dp := findMetric(t, collect(t, rig), metricHTTPDuration).Data.(metricdata.Histogram[float64]).DataPoints
	if got := attrMap(dp[0].Attributes)["error.type"]; got != OutcomeConflict {
		t.Errorf("error.type = %q, want the command outcome", got)
	}
	// HTTP → command spans are nested and both carry the bounded command name.
	var names []string
	for _, s := range rig.spans.Ended() {
		names = append(names, s.Name())
	}
	if strings.Join(names, ",") != "transaction.save,POST /api/v1/ledger/commands" {
		t.Errorf("span names = %v", names)
	}
}

func TestCommandAndTransactionSpans(t *testing.T) {
	rig := newTestRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	ctx, span := rig.tracer.Start(ctx, "GET /api/v1/ledger/commands")
	cmdCtx, cmd := rig.Commands().Start(ctx, "transaction.save")
	txCtx, tx := rig.StartTransaction(cmdCtx, "ledger.write")
	tx.LockAcquired()
	if !oteltrace.SpanFromContext(txCtx).SpanContext().IsValid() {
		t.Fatal("transaction context carries no span for GORM")
	}
	tx.End(TxCommitted, nil)
	tx.End(TxRolledBack, errors.New(secret)) // ignored: already ended
	cmd.End(OutcomeOK)
	cmd.End(OutcomeUnavailable) // ignored
	span.End()

	spans := rig.spans.Ended()
	if len(spans) != 3 {
		t.Fatalf("got %d spans, want http, command and transaction", len(spans))
	}
	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range spans {
		byName[s.Name()] = s
	}
	txSpan, cmdSpan := byName["db.transaction ledger.write"], byName["transaction.save"]
	if txSpan == nil || cmdSpan == nil {
		t.Fatalf("missing spans: %v", byName)
	}
	if txSpan.Parent().SpanID() != cmdSpan.SpanContext().SpanID() || cmdSpan.Parent().SpanID() != span.SpanContext().SpanID() {
		t.Error("spans are not nested http → command → transaction")
	}
	if len(txSpan.Events()) != 1 || txSpan.Events()[0].Name != "db.lock_acquired" {
		t.Errorf("lock events = %+v", txSpan.Events())
	}
	if txSpan.Status().Code == codes.Error {
		t.Error("committed transaction marked as error")
	}
	for _, a := range txSpan.Attributes() {
		if a.Key == "db.transaction.outcome" && a.Value.AsString() != TxCommitted {
			t.Errorf("transaction outcome = %v, want the first End", a.Value)
		}
	}

	// A failed transaction keeps only the error type, never its message.
	_, failed := rig.StartTransaction(ctx, secret)
	failed.End(secret, errors.New("pq: "+secret))
	failedSpans := rig.spans.Ended()
	failedSpan := failedSpans[len(failedSpans)-1]
	if failedSpan.Name() != "db.transaction "+unknownLabel {
		t.Errorf("operation name = %q, want it bounded", failedSpan.Name())
	}
	if failedSpan.Status().Code != codes.Error || strings.Contains(failedSpan.Status().Description, secret) {
		t.Errorf("failed transaction status = %+v", failedSpan.Status())
	}
	attrs := map[string]string{}
	for _, a := range failedSpan.Attributes() {
		attrs[string(a.Key)] = a.Value.AsString()
	}
	if attrs["db.transaction.outcome"] != unknownLabel || attrs["error.type"] != "*errors.errorString" {
		t.Errorf("failed transaction attrs = %v", attrs)
	}
	if strings.Contains(fmt.Sprint(failedSpan.Attributes()), secret) {
		t.Errorf("error message leaked into span attributes: %v", failedSpan.Attributes())
	}

	rm := collect(t, rig)
	outcomes := findMetric(t, rm, metricCommandOutcomes).Data.(metricdata.Sum[int64]).DataPoints
	if len(outcomes) != 1 || outcomes[0].Value != 1 {
		t.Fatalf("outcome points = %+v, want a single count", outcomes)
	}
	if got := attrMap(outcomes[0].Attributes); got["command"] != "transaction.save" || got["outcome"] != OutcomeOK {
		t.Errorf("outcome attrs = %v", got)
	}
}

func TestRecordPoolStats(t *testing.T) {
	rig := newTestRig(t)
	ctx := context.Background()
	record := func(s sql.DBStats) { rig.RecordPoolStats(ctx, PoolNameLedger, s) }
	record(sql.DBStats{MaxOpenConnections: 10, InUse: 3, Idle: 5, WaitCount: 2, WaitDuration: 1500 * time.Millisecond})
	record(sql.DBStats{MaxOpenConnections: 10, InUse: 1, Idle: 9, WaitCount: 5, WaitDuration: 2500 * time.Millisecond})
	// A replaced pool reports lower cumulative counters: no negative delta.
	record(sql.DBStats{MaxOpenConnections: 10, InUse: 0, Idle: 10, WaitCount: 0, WaitDuration: 0})

	rm := collect(t, rig)
	waitCount := findMetric(t, rm, metricPoolWaitCount).Data.(metricdata.Sum[int64]).DataPoints
	if len(waitCount) != 1 || waitCount[0].Value != 5 {
		t.Errorf("wait count delta = %+v, want 5", waitCount)
	}
	waitTime := findMetric(t, rm, metricPoolWaitTime).Data.(metricdata.Histogram[float64]).DataPoints
	if len(waitTime) != 1 || waitTime[0].Sum != 2.5 {
		t.Errorf("wait time delta = %+v s, want 2.5", waitTime)
	}
	conns := findMetric(t, rm, metricPoolConnections).Data.(metricdata.Gauge[int64]).DataPoints
	states := map[string]int64{}
	for _, dp := range conns {
		states[attrMap(dp.Attributes)["db.client.connection.state"]] = dp.Value
	}
	if states["used"] != 0 || states["idle"] != 10 {
		t.Errorf("connection gauges = %v, want last snapshot", states)
	}
	for _, dp := range conns {
		if got := attrMap(dp.Attributes)["db.client.connection.pool.name"]; got != PoolNameLedger {
			t.Errorf("pool name = %q", got)
		}
	}

	rig.RecordPoolStats(ctx, secret, sql.DBStats{MaxOpenConnections: 1})
	for key := range attributeKeys(collect(t, rig)) {
		switch key {
		case "db.client.connection.pool.name", "db.client.connection.state":
		default:
			t.Errorf("unexpected pool metric attribute %q", key)
		}
	}
}

func TestLabelAllowlists(t *testing.T) {
	cases := []struct {
		name             string
		bind             func(string) string
		allowed, unknown string
	}{
		{"command", boundedCommand, "transaction.save", "transaction.delete"},
		{"outcome", boundedOutcome, OutcomeConflict, "stale_revision"},
		{"db operation", boundedTxOperation, "ledger.write", "ledger.delete"},
		{"transaction outcome", boundedTxOutcome, TxCommitted, "uncertain"},
		{"pool", boundedPool, PoolNameLedger, "pool-2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.bind(tc.allowed); got != tc.allowed {
				t.Errorf("allowed %q became %q", tc.allowed, got)
			}
			// Well-formed but unlisted values must not become new series.
			for _, in := range []string{tc.unknown, "", secret, "Stale", strings.Repeat("a", 65)} {
				if got := tc.bind(in); got != unknownLabel {
					t.Errorf("%q became %q, want %q", in, got, unknownLabel)
				}
			}
		})
	}
}

func TestUnlistedCommandAndPoolAreUnknown(t *testing.T) {
	rig := newTestRig(t)
	ctx := context.Background()
	_, cmd := rig.Commands().Start(ctx, "transfer.delete")
	cmd.End("Stale Revision")
	rig.RecordPoolStats(ctx, "pool-2", sql.DBStats{InUse: 1})

	rm := collect(t, rig)
	outcomes := findMetric(t, rm, metricCommandOutcomes).Data.(metricdata.Sum[int64]).DataPoints
	if got := attrMap(outcomes[0].Attributes); got["command"] != unknownLabel || got["outcome"] != unknownLabel {
		t.Errorf("command attrs = %v", got)
	}
	spans := rig.spans.Ended()
	if len(spans) != 1 || spans[0].Name() != unknownLabel {
		t.Errorf("unlisted command span = %v", spans)
	}
	seen := map[string]bool{}
	for _, dp := range findMetric(t, rm, metricPoolConnections).Data.(metricdata.Gauge[int64]).DataPoints {
		seen[attrMap(dp.Attributes)["db.client.connection.pool.name"]] = true
	}
	if !seen[unknownLabel] || seen["pool-2"] {
		t.Errorf("pool names = %v, want only %q", seen, unknownLabel)
	}
}

func TestErrorTypeName(t *testing.T) {
	if got := ErrorTypeName(nil); got != "none" {
		t.Errorf("nil = %q", got)
	}
	if got := ErrorTypeName(fmt.Errorf("wrap: %w", errors.New(secret))); got != "*fmt.wrapError" || strings.Contains(got, secret) {
		t.Errorf("wrapped = %q", got)
	}
}
