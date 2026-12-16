# `internal/telemetry`

Observability adapter for the Moneko API (DUC-35). It is the only package
that imports the OpenTelemetry SDK. Domain and use cases never import it;
they receive `context.Context` only.

Pins: Go 1.27.5, OTel 1.48.0, Gin 1.12.0. Export is OTLP gRPC
(`otlptracegrpc`, `otlpmetricgrpc`). Nothing is exported unless
`Config.OTLPEndpoint` is set.

## Guarantees

- **Labels are finite.** Each label has an allowlist; any other value becomes
  `unknown`. Unknown methods become `_OTHER`; unmatched requests use the
  route `unmatched`. Current allowlists (`labels.go`):

  | Label | Allowed values |
  | --- | --- |
  | HTTP method | `GET`, `HEAD`, `POST`, `PUT`, `PATCH`, `DELETE`, `CONNECT`, `OPTIONS`, `TRACE` |
  | route | Gin route template as registered |
  | command | `transaction.save`, `snapshot.read` |
  | outcome | `ok`, `rejected`, `conflict`, `commit_uncertain`, `dependency_failed`, `invalid_request` |
  | db operation | `ledger.write`, `snapshot.read` |
  | transaction outcome | `committed`, `rolled_back`, `failed` |
  | pool | `ledger` |
- **No sensitive data.** Raw paths, query strings, headers, cookies, client
  addresses and bodies are never read. Error values contribute only their Go
  type name (`ErrorTypeName`), never their message. The log handler also
  redacts a denylist of keys (payload, notes, amounts, identity, SQL, DSN) as a
  backstop; do not rely on it.
- **Exporter availability cannot change a ledger outcome.** `Setup` does not
  dial. Export runs in SDK background goroutines. Only `Shutdown` is
  synchronous and returns its error for the caller to log.
- **One request log line.** Handlers classify with `SetOutcome` (or by ending
  a `Command`) instead of logging failures themselves.

## Wiring in `cmd/moneko-api`

```go
tel, err := telemetry.Setup(telemetry.Config{
	ServiceName:    "moneko-api",
	ServiceVersion: version,
	Environment:    env,
	OTLPEndpoint:   cfg.OTLPEndpoint, // "127.0.0.1:4317"; empty = no export
	OTLPInsecure:   true,             // loopback Collector only
	LogLevel:       slog.LevelInfo,
})
if err != nil {
	return err // invalid configuration is a startup failure
}
tel.InstallGlobals() // optional
defer func() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		tel.Logger().WarnContext(ctx, "telemetry shutdown failed", "error_type", telemetry.ErrorTypeName(err))
	}
}()
```

`InstallGlobals` sets the global tracer and meter providers, the W3C
`TraceContext` propagator and an error handler that writes SDK export errors
to the JSON logger as `telemetry export failed`.

## HTTP (`internal/adapters/httpapi`)

```go
engine := gin.New()
engine.Use(tel.GinMiddleware()) // before routes
```

Per request: server span `"<METHOD> <route template>"`, metrics
`http.server.active_requests` and `http.server.request.duration`
(method, route, status, `error.type`), one JSON log `http.request`
(`event`, `request_id`, `method`, `route`, `status`, `duration_ms`,
`outcome`, `trace_id`, `span_id`), response header `X-Request-Id`.
A recovered panic gets a 500 only when nothing was written yet; otherwise the
status already sent is recorded. Either way it is a failure with outcome
`unclassified`, and only the panic type name is recorded.

Classify a rejected request where it is handled:

```go
switch {
case errors.Is(err, ledger.ErrStaleRevision):
	telemetry.SetOutcome(c, telemetry.OutcomeConflict)
	c.JSON(http.StatusConflict, envelope)
case errors.Is(err, ledger.ErrRule):
	telemetry.SetOutcome(c, telemetry.OutcomeRejected)
	c.JSON(http.StatusUnprocessableEntity, envelope)
default:
	telemetry.SetOutcome(c, telemetry.OutcomeUnavailable)
	c.JSON(http.StatusInternalServerError, envelope)
}
```

Log levels: 2xx/3xx `INFO`, 4xx `WARN`, 5xx `ERROR`. Without a code, a
failed request is logged as `unclassified`.

New outcome codes must be added to the allowlist in this package; any other
value becomes `unknown`.

## Ledger command (`internal/adapters/httpapi`)

```go
outcome := telemetry.OutcomeUnavailable
ctx, cmd := tel.Commands().Start(c.Request.Context(), "transaction.save")
c.Request = c.Request.WithContext(ctx) // let the middleware read cmd.End's outcome
defer cmd.End(outcome)                  // deferred call reads outcome when it runs

err = useCase.Save(c.Request.Context(), input)
switch {
case errors.Is(err, nil):
	outcome = telemetry.OutcomeOK
	c.JSON(http.StatusCreated, envelope)
case errors.Is(err, ledger.ErrStaleRevision):
	outcome = telemetry.OutcomeConflict
	c.JSON(http.StatusConflict, envelope)
}
```

- `outcome` is declared before the `defer`, so the deferred `cmd.End` sees the
  final value. `defer cmd.End(telemetry.OutcomeUnavailable)` would pass that
  value immediately.
- The middleware reads the command outcome only from the context attached to
  `c.Request`. If you do not replace `c.Request`, call
  `telemetry.SetOutcome(c, outcome)` yourself. `SetOutcome` wins when both
  are present.

Recorded: span `transaction.save`, `ledger.command.outcomes` and
`ledger.command.duration` with labels `command`, `outcome`. A second `End`
is ignored.

## Database transaction (`internal/adapters/postgres`)

```go
txCtx, span := tel.StartTransaction(ctx, "ledger.write")
err := db.WithContext(txCtx).Transaction(func(tx *gorm.DB) error {
	// SELECT ... FOR UPDATE on the ledger row
	span.LockAcquired()
	// writes on tx only
	return nil
})
// Transaction has returned, so the commit or rollback really happened.
switch {
case err == nil:
	span.End(telemetry.TxCommitted, nil)
case errors.Is(err, ledger.ErrRule): // the callback rejected, GORM rolled back
	span.End(telemetry.TxRolledBack, err)
default: // failed or unknown commit result; the caller reports the command
	span.End(telemetry.TxFailed, err)
}
```

End the span exactly once, after `Transaction` returns. Ending it inside the
callback would record `committed` before the commit ran. Do not `defer` it
unless the deferred function also ends on early returns.

Recorded: span `db.transaction ledger.write` with `db.system.name`,
`db.operation.name`, `db.transaction.outcome` and, on failure, `error.type`
(type name only). Pass `txCtx` to GORM so the span follows the request
deadline. Do not add SQL text, tables or arguments; do not install a GORM
callback that records statements. A commit whose result is unknown (for
example a lost connection on commit) ends with `TxFailed` and the command
reports `OutcomeUncertain`.

## Pool stats (`cmd/moneko-api`)

```go
sqlDB, err := gormDB.DB()
go func() {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			tel.RecordPoolStats(ctx, telemetry.PoolNameLedger, sqlDB.Stats())
		}
	}
}()
```

Recorded with label `db.client.connection.pool.name=ledger`:
`db.client.connection.count` (state `used`/`idle`), `db.client.connection.max`,
`db.client.connection.pending_requests.delta`,
`db.client.connection.wait_time` (seconds, per-interval delta).

## Local verification

With a Collector on `127.0.0.1:14317` (see `docs/plans/002-backend-spike.md`):

```sh
cd backend
go test -count=1 ./internal/telemetry/
go test -race -count=1 ./internal/telemetry/
OTEL_EXPORTER_OTLP_ENDPOINT=127.0.0.1:14317 go run ./cmd/moneko-api
```

Unit tests use in-memory exporters and assert the exported attributes, metric
labels, log keys and the absence of request data.
