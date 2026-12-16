package telemetry

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	// outcomeKey stores the stable outcome code set by SetOutcome.
	outcomeKey = "moneko.telemetry.outcome"
	// RequestIDHeader carries a per-request correlation ID back to the client.
	RequestIDHeader = "X-Request-Id"
	// RequestIDKey is the Gin key holding the generated request ID.
	RequestIDKey = "moneko.telemetry.requestID"
)

// SetOutcome records the stable outcome code of a handled request. Codes
// outside the outcome allowlist (the Outcome* constants) become unknownLabel.
// Handlers call this instead of logging the failure again; the middleware
// logs each request exactly once.
func SetOutcome(c *gin.Context, code string) {
	c.Set(outcomeKey, boundedOutcome(code))
}

func outcomeOf(c *gin.Context, status int) string {
	if v, ok := c.Get(outcomeKey); ok {
		if code, ok := v.(string); ok {
			return code
		}
	}
	if status < http.StatusBadRequest {
		return OutcomeOK
	}
	if cmd := CommandFromContext(c.Request.Context()); cmd != nil {
		return cmd.outcome()
	}
	return unmatchedOutcome
}

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

// GinMiddleware returns middleware that, for every request:
//
//   - extracts W3C traceparent and starts a server span named
//     "<METHOD> <route template>",
//   - updates http.server.active_requests and records
//     http.server.request.duration with method, route template, status code
//     and error code labels,
//   - writes one JSON log line "http.request" with request_id, trace_id,
//     span_id, route, method, status, duration_ms and outcome,
//   - sets the X-Request-Id response header,
//   - recovers a handler panic: it aborts with a 500 when nothing has been
//     written yet, and otherwise keeps the status already sent. The request is
//     always recorded as a failure with outcome "unclassified" and the panic
//     type name only.
//
// Raw paths, query strings, headers, client addresses and bodies are never
// read into telemetry.
func (t *Telemetry) GinMiddleware() gin.HandlerFunc {
	prop := propagation.TraceContext{}
	return func(c *gin.Context) {
		start := time.Now()
		ctx := prop.Extract(c.Request.Context(), propagation.HeaderCarrier(c.Request.Header))
		method := boundedMethod(c.Request.Method)

		route := boundedRoute(c.FullPath())
		ctx, span := t.tracer.Start(ctx, method+" "+route,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(semconv.HTTPRequestMethodKey.String(method)),
		)
		defer span.End()
		c.Request = c.Request.WithContext(ctx)

		requestID := newRequestID()
		c.Header(RequestIDHeader, requestID)
		c.Set(RequestIDKey, requestID)

		methodAttrs := metric.WithAttributes(semconv.HTTPRequestMethodKey.String(method))
		t.httpActive.Add(ctx, 1, methodAttrs)
		defer t.httpActive.Add(ctx, -1, methodAttrs)

		panicked := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
					// The panic value may hold SQL arguments or personal data.
					span.AddEvent("panic", trace.WithAttributes(
						attribute.String("exception.type", fmt.Sprintf("%T", r)),
					))
					if c.Writer.Written() {
						// The status and maybe part of the body are already
						// sent; claim only what the client received.
						c.Abort()
						return
					}
					c.AbortWithStatus(http.StatusInternalServerError)
				}
			}()
			c.Next()
		}()

		status := c.Writer.Status()
		if status < 200 || status > 599 {
			status = http.StatusInternalServerError
		}
		elapsed := time.Since(start)
		outcome := unmatchedOutcome
		failed := true
		if !panicked {
			outcome = outcomeOf(c, status)
			failed = status >= http.StatusBadRequest
		}

		attrs := []attribute.KeyValue{
			semconv.HTTPRequestMethodKey.String(method),
			semconv.HTTPRoute(route),
			semconv.HTTPResponseStatusCode(status),
		}
		if failed {
			attrs = append(attrs, semconv.ErrorTypeKey.String(outcome))
			span.SetStatus(codes.Error, "http request failed")
		}
		span.SetAttributes(attrs...)

		t.httpDuration.Record(ctx, elapsed.Seconds(), metric.WithAttributes(attrs...))

		// Handlers report failures with SetOutcome and do not log again.
		level := logLevelFor(status)
		if panicked {
			level = slog.LevelError
		}
		t.logger.LogAttrs(ctx, level, "http.request",
			slog.String("event", "http.request"),
			slog.String("request_id", requestID),
			slog.String("method", method),
			slog.String("route", route),
			slog.Int("status", status),
			slog.Int64("duration_ms", elapsed.Milliseconds()),
			slog.String("outcome", outcome),
		)
	}
}

func logLevelFor(status int) slog.Level {
	switch {
	case status >= http.StatusInternalServerError:
		return slog.LevelError
	case status >= http.StatusBadRequest:
		return slog.LevelWarn
	}
	return slog.LevelInfo
}
