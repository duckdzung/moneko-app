package telemetry

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
)

// Outcome codes for ledger commands and HTTP requests, and results for
// database transactions. Only these values are accepted as labels; the
// allowlists in labels.go are the single source of truth.
const (
	OutcomeOK          = "ok"
	OutcomeRejected    = "rejected"          // business rule, no write attempted
	OutcomeConflict    = "conflict"          // stale revision or duplicate key mismatch
	OutcomeUncertain   = "commit_uncertain"  // commit outcome unknown; reconcile
	OutcomeUnavailable = "dependency_failed" // database or dependency failure
	OutcomeInvalid     = "invalid_request"   // wire or validation failure

	TxCommitted  = "committed"
	TxRolledBack = "rolled_back"
	TxFailed     = "failed"
)

type commandKey struct{}

// Command is one running ledger command. End it exactly once.
type Command struct {
	span     trace.Span
	command  string
	started  time.Time
	outcomes metric.Int64Counter
	duration metric.Float64Histogram
	mu       sync.Mutex
	ended    bool
	result   string
}

func (cmd *Command) outcome() string {
	cmd.mu.Lock()
	defer cmd.mu.Unlock()
	return cmd.result
}

// End records the outcome counter and duration and closes the span. Only
// allowlisted codes (the Outcome* constants) are
// kept; any other value becomes unknownLabel. Later calls are ignored.
func (cmd *Command) End(outcome string) {
	outcome = boundedOutcome(outcome)
	cmd.mu.Lock()
	if cmd.ended {
		cmd.mu.Unlock()
		return
	}
	cmd.ended = true
	cmd.result = outcome
	cmd.mu.Unlock()

	attrs := metric.WithAttributes(
		attribute.String("command", cmd.command),
		attribute.String("outcome", outcome),
	)
	cmd.outcomes.Add(context.Background(), 1, attrs)
	cmd.duration.Record(context.Background(), time.Since(cmd.started).Seconds(), attrs)
	spanAttrs := []attribute.KeyValue{
		attribute.String("ledger.command", cmd.command),
		attribute.String("ledger.outcome", outcome),
	}
	cmd.span.SetAttributes(spanAttrs...)
	if outcome != OutcomeOK {
		cmd.span.SetStatus(codes.Error, "command "+outcome)
	}
	cmd.span.End()
}

// Start opens a command span for an allowlisted command and returns a context
// carrying it. Other names become unknownLabel. The middleware reads the
// outcome End recorded only when the returned context reaches the request
// (see GinMiddleware).
func (c *Commands) Start(ctx context.Context, command string) (context.Context, *Command) {
	command = boundedCommand(command)
	ctx, span := c.tracer.Start(ctx, command,
		trace.WithAttributes(attribute.String("ledger.command", command)))
	cmd := &Command{
		span:     span,
		command:  command,
		started:  time.Now(),
		outcomes: c.outcomes,
		duration: c.duration,
	}
	return context.WithValue(ctx, commandKey{}, cmd), cmd
}

// Commands records ledger.command.outcomes and ledger.command.duration with
// the labels command and outcome.
type Commands struct {
	tracer   trace.Tracer
	outcomes metric.Int64Counter
	duration metric.Float64Histogram
}

// CommandFromContext returns the running command, or nil.
func CommandFromContext(ctx context.Context) *Command {
	cmd, _ := ctx.Value(commandKey{}).(*Command)
	return cmd
}

// Commands returns the ledger command recorder.
func (t *Telemetry) Commands() *Commands { return t.commands }

func (t *Telemetry) initCommands() error {
	outcomes, err := t.meter.Int64Counter(metricCommandOutcomes)
	if err != nil {
		return fmt.Errorf("telemetry: %s: %w", metricCommandOutcomes, err)
	}
	duration, err := t.meter.Float64Histogram(metricCommandDuration,
		metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(histogramBuckets...))
	if err != nil {
		return fmt.Errorf("telemetry: %s: %w", metricCommandDuration, err)
	}
	t.commands = &Commands{tracer: t.tracer, outcomes: outcomes, duration: duration}
	return nil
}

// TxSpan is the database transaction span: HTTP → command → transaction.
type TxSpan struct {
	span trace.Span
	mu   sync.Mutex
	done bool
}

// StartTransaction opens a database transaction span as a child of the
// command span in ctx. operation is an allowlisted name ("ledger.write" or
// "snapshot.read"); other names become unknownLabel.
// Pass the returned context to every GORM call inside the transaction so the
// span is cancelled with the request; never pass span attributes from SQL.
func (t *Telemetry) StartTransaction(ctx context.Context, operation string) (context.Context, *TxSpan) {
	ctx, span := t.tracer.Start(ctx, "db.transaction "+boundedTxOperation(operation),
		trace.WithAttributes(
			semconv.DBSystemNamePostgreSQL,
			attribute.String("db.operation.name", boundedTxOperation(operation)),
		))
	return ctx, &TxSpan{span: span}
}

// LockAcquired marks the ledger lock wait as a span event.
func (s *TxSpan) LockAcquired() { s.event("db.lock_acquired") }

func (s *TxSpan) event(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	s.span.AddEvent(name)
}

// End closes the transaction span. outcome is one of TxCommitted,
// TxRolledBack or TxFailed; other values become unknownLabel. err is optional
// and only its type name is kept. Call it exactly once, after GORM's
// Transaction has returned so the recorded result includes the commit or
// rollback. Later calls are ignored.
func (s *TxSpan) End(outcome string, err error) {
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.done = true
	s.mu.Unlock()

	outcome = boundedTxOutcome(outcome)
	s.span.SetAttributes(attribute.String("db.transaction.outcome", outcome))
	if err != nil {
		// Type name only; the message may hold SQL arguments.
		s.span.SetStatus(codes.Error, "transaction "+outcome)
		s.span.SetAttributes(semconv.ErrorType(err))
	}
	s.span.End()
}
