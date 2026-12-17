// Command moneko-api runs the local ledger API.
//
// Demo mode uses a fixed synthetic identity. Auth mode resolves the owner from
// a session, never from a request's choice of ledger. The listener stays on
// numeric loopback unless MONEKO_RUNTIME=container opts in explicitly; see
// config.go. That runtime requires auth mode and never serves the demo.
//
// Startup is synchronous for configuration, telemetry.Setup (which never dials
// the Collector), database open, migration and seed. Signal export is optional
// and runs in background SDK goroutines; an unavailable Collector never changes
// a ledger outcome.
package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/adapters/httpapi"
	"github.com/duckdzung/moneko-app/backend/internal/adapters/postgres"
	"github.com/duckdzung/moneko-app/backend/internal/auth"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/usecase"
	"github.com/duckdzung/moneko-app/backend/internal/telemetry"
	"github.com/gin-gonic/gin"
)

// demoPrincipal is the one synthetic owner of the local demo ledger. It is a
// constant on purpose: making it configurable would make the identity selectable.
const demoPrincipal = "local-demo"

// DemoIdentity is the fixed synthetic principal of the local demo.
type DemoIdentity struct{ LedgerIDValue string }

func (d DemoIdentity) LedgerID(*gin.Context) (string, bool) {
	return d.LedgerIDValue, d.LedgerIDValue != ""
}

const (
	shutdownTimeout    = 10 * time.Second
	telemetryFlushWait = 5 * time.Second
	poolStatsInterval  = 10 * time.Second
)

// stageError names where startup failed. The wrapped cause is never logged:
// driver and migration errors can echo statements or connection input.
type stageError struct {
	stage string
	hint  string // static guidance, never derived from the cause
	err   error
}

func (e *stageError) Error() string { return e.stage + ": " + e.hint }
func (e *stageError) Unwrap() error { return e.err }

// loggerBeforeTelemetry writes plain JSON until the classifying logger exists.
var loggerBeforeTelemetry = slog.New(slog.NewJSONHandler(os.Stderr, nil))

func main() {
	if err := run(); err != nil {
		// Safe fields only: the stage and a static hint. No cause text, no DSN.
		var failed *stageError
		if errors.As(err, &failed) {
			loggerBeforeTelemetry.Error("moneko-api failed", "stage", failed.stage, "hint", failed.hint)
		} else {
			loggerBeforeTelemetry.Error("moneko-api failed", "stage", "serve")
		}
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	listenAddr, dsn, mode, origin := cfg.ListenAddr, cfg.DBDSN, cfg.Mode, cfg.PublicOrigin
	otlpEndpoint := cfg.OTLPEndpoint

	// Telemetry is always set up, with or without export, so every application
	// log line is JSON and trace correlated. Setup never contacts the Collector.
	tel, err := telemetry.Setup(telemetry.Config{
		OTLPEndpoint: otlpEndpoint,
		OTLPInsecure: otlpEndpoint != "",
		LogOutput:    os.Stderr,
	})
	if err != nil {
		return &stageError{stage: "telemetry", hint: "telemetry setup failed; check MONEKO_OTLP_ENDPOINT", err: err}
	}
	tel.InstallGlobals()
	log := tel.Logger()
	slog.SetDefault(log)
	// No Gin debug output (routes, headers, warnings) and no default recovery.
	gin.SetMode(gin.ReleaseMode)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.InfoContext(ctx, "moneko-api starting", "mode", mode, "runtime", string(cfg.Runtime), "listen", listenAddr, "otlp_export", otlpEndpoint != "")

	db, err := postgres.Open(dsn, 8, 2)
	if err != nil {
		return &stageError{stage: "open-database", hint: "cannot open the database; check MONEKO_DB_DSN and that PostgreSQL is reachable", err: err}
	}
	sqlDB, err := db.DB()
	if err != nil {
		return &stageError{stage: "open-database", hint: "cannot access the database pool", err: err}
	}
	if err := postgres.Migrate(ctx, db); err != nil {
		_ = sqlDB.Close()
		return &stageError{stage: "migrate", hint: "schema migration failed; the database was not changed partially", err: err}
	}
	clock := func(context.Context) time.Time { return time.Now() }
	deps := httpapi.Dependencies{
		Service:   usecase.NewService(postgres.NewStoreWithTelemetry(db, tel), clock),
		Telemetry: tel,
	}
	if mode == "auth" {
		deps.Auth, err = auth.New(authStore{postgres.NewAuthStore(db)}, clock, auth.Options{})
		if err != nil {
			_ = sqlDB.Close()
			return &stageError{stage: "auth", hint: "cannot initialize authentication", err: err}
		}
		deps.PublicOrigin = origin
		deps.AuthOptions.Clock = clock
	} else {
		ledgerID, seedErr := postgres.EnsureSeeded(ctx, db, demoPrincipal, domain.BusinessDay(clock(ctx)))
		if seedErr != nil {
			_ = sqlDB.Close()
			return &stageError{stage: "seed", hint: "synthetic seed failed", err: seedErr}
		}
		deps.Identity = DemoIdentity{LedgerIDValue: ledgerID}
	}
	router, err := httpapi.NewRouter(deps)
	if err != nil {
		_ = sqlDB.Close()
		return &stageError{stage: "router", hint: "cannot build the HTTP router", err: err}
	}

	server := &http.Server{
		Addr:              listenAddr,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 * 1024,
	}

	// Pool gauges: simple periodic sampling of the one ledger pool.
	poolCtx, stopPool := context.WithCancel(ctx)
	defer stopPool()
	go func() {
		tick := time.NewTicker(poolStatsInterval)
		defer tick.Stop()
		for {
			select {
			case <-poolCtx.Done():
				return
			case <-tick.C:
				tel.RecordPoolStats(context.Background(), telemetry.PoolNameLedger, sqlDB.Stats())
			}
		}
	}()

	serveErr := make(chan error, 1)
	go func() { serveErr <- server.ListenAndServe() }()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	serveFailure := func(err error) *stageError {
		return &stageError{stage: "serve", hint: "HTTP server stopped; check that the listen address and port are available", err: err}
	}
	select {
	case err := <-serveErr:
		return closeAll(shutdownCtx, cancel, log, sqlDB, tel, serveFailure(err))
	case <-ctx.Done():
	}
	// Order: stop HTTP (drain) → stop sampling → close the pool → flush telemetry.
	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
		log.WarnContext(ctx, "http shutdown forced", "error_type", telemetry.ErrorTypeName(err))
	}
	stopPool()
	if err := closePool(sqlDB); err != nil {
		log.WarnContext(ctx, "database pool close failed", "error_type", telemetry.ErrorTypeName(err))
	}
	flushTelemetry(log, tel)
	log.InfoContext(ctx, "moneko-api stopped cleanly")
	return nil
}

func closeAll(shutdownCtx context.Context, cancel context.CancelFunc, log *slog.Logger, sqlDB *sql.DB, tel *telemetry.Telemetry, failure *stageError) *stageError {
	defer cancel()
	_ = sqlDB.Close()
	flushTelemetry(log, tel)
	return failure
}

func closePool(sqlDB *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var closeErr error
	done := make(chan struct{})
	go func() {
		closeErr = sqlDB.Close()
		close(done)
	}()
	select {
	case <-done:
		return closeErr
	case <-ctx.Done():
		return errors.New("database pool close timed out")
	}
}

// flushTelemetry ends the exporters gracefully. A flush failure is logged by
// type only and is never a ledger failure.
func flushTelemetry(log *slog.Logger, tel *telemetry.Telemetry) {
	ctx, cancel := context.WithTimeout(context.Background(), telemetryFlushWait)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		log.WarnContext(ctx, "telemetry shutdown failed", "error_type", telemetry.ErrorTypeName(err))
	}
}
