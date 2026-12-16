// Package postgres is the persistence adapter. It owns GORM models, ledger-scoped
// queries, the ledger lock and versioned SQL migrations. It implements the
// use-case ports and never returns GORM models to the use case.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/usecase"
	"github.com/duckdzung/moneko-app/backend/internal/telemetry"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// Open connects with one explicit pool and a silent default logger: GORM's default
// logger prints SQL with bound arguments on errors and slow queries, which would
// leak notes and amounts. Telemetry is wired separately and must not capture them.
func Open(dsn string, maxOpen, maxIdle int) (*gorm.DB, error) {
	if maxOpen < 2 {
		return nil, fmt.Errorf("postgres pool needs at least 2 connections, got %d", maxOpen)
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(maxIdle)
	sqlDB.SetConnMaxLifetime(30 * time.Minute)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	return db, nil
}

// Migrate applies every embedded versioned SQL file, in order, exactly once.
// An advisory lock serializes concurrent runners; each file runs in one transaction.
func Migrate(ctx context.Context, db *gorm.DB) error {
	conn, err := db.DB()
	if err != nil {
		return err
	}
	raw, err := conn.Conn(ctx)
	if err != nil {
		return err
	}
	defer raw.Close()

	if _, err := raw.ExecContext(ctx, `SELECT pg_advisory_lock(hashtext('moneko.schema_migrations'))`); err != nil {
		return err
	}
	defer raw.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtext('moneko.schema_migrations'))`)

	if _, err := raw.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    text PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return err
	}
	for _, m := range migrationFiles {
		var applied bool
		if err := raw.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, m.name).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		tx, err := raw.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, m.name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %s commit: %w", m.name, err)
		}
	}
	return nil
}

// EnsureSeeded returns the private synthetic ledger of owner, creating it once
// with the given initial business day. Repeated calls never change revision or
// business day, so an API restart returns the same snapshot.
func EnsureSeeded(ctx context.Context, db *gorm.DB, owner string, businessDay string) (string, error) {
	var ledgerID string
	err := db.WithContext(ctx).Raw(`SELECT moneko_seed_ledger(?, ?::date)`, owner, businessDay).Scan(&ledgerID).Error
	if err != nil {
		return "", err
	}
	if ledgerID == "" {
		return "", errors.New("seed returned no ledger")
	}
	return ledgerID, nil
}

// Store is one ledger store over one database pool. It is safe for concurrent use.
type Store struct {
	db *gorm.DB
	// tel is optional. Tests and callers without telemetry leave it nil and
	// every telemetry call below becomes a no-op.
	tel *telemetry.Telemetry
	// hooks are set only by in-package tests to force faults and synchronization
	// deterministically. Nothing outside a _test.go file in this package can set them.
	hooks testHooks
}

type testHooks struct {
	beforeLock func(ctx context.Context, ledgerID string)
	afterLock  func(ctx context.Context, ledgerID string)
	// failAfterInsert forces a failure after the entry row is written inside the transaction.
	failAfterInsert bool
	// failAfterCommit reports an error after COMMIT succeeded (lost acknowledgement).
	failAfterCommit bool
}

var _ usecase.Store = (*Store)(nil)

func NewStore(db *gorm.DB) *Store { return &Store{db: db} }

// NewStoreWithTelemetry returns a store that brackets every ledger transaction
// with a database span. It records only the operation name, the outcome and
// error type names: never SQL text, arguments, ledger identities or DSN.
func NewStoreWithTelemetry(db *gorm.DB, tel *telemetry.Telemetry) *Store {
	return &Store{db: db, tel: tel}
}

// txTrace is the per-transaction recorder; a nil receiver does nothing.
type txTrace struct{ span *telemetry.TxSpan }

func (t *txTrace) lockAcquired() {
	if t != nil && t.span != nil {
		t.span.LockAcquired()
	}
}

func (t *txTrace) end(outcome string, err error) {
	if t != nil && t.span != nil {
		t.span.End(outcome, err)
	}
}

func (s *Store) InLedgerTx(ctx context.Context, ledgerID string, write bool, fn func(usecase.LedgerTx) error) error {
	if s.hooks.beforeLock != nil {
		s.hooks.beforeLock(ctx, ledgerID)
	}
	operation := "snapshot.read"
	if write {
		operation = "ledger.write"
	}
	trace := &txTrace{}
	if s.tel != nil {
		ctx, trace.span = s.tel.StartTransaction(ctx, operation)
	}
	// callbackErr is the error the use-case callback returned, if it ran at all.
	var callbackErr error
	opts := &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	lock := ""
	if !write {
		opts.Isolation = sql.LevelRepeatableRead
		opts.ReadOnly = true
	} else {
		lock = " FOR UPDATE"
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			Revision    int64
			BusinessDay string
		}
		result := tx.Raw(`SELECT revision, to_char(business_day, 'YYYY-MM-DD') AS business_day
			FROM ledgers WHERE id = ?::uuid`+lock, ledgerID).Scan(&row)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 || row.BusinessDay == "" {
			return usecase.ErrLedgerNotFound
		}
		ledger := &ledgerTx{
			tx: tx, write: write, ledgerID: ledgerID, hooks: &s.hooks,
			revision: row.Revision, businessDay: row.BusinessDay,
		}
		if s.hooks.afterLock != nil {
			s.hooks.afterLock(ctx, ledgerID)
		}
		if write {
			trace.lockAcquired() // the ledger row lock is held from here to commit or rollback
		}
		callbackErr = fn(ledger)
		return callbackErr
	}, opts)

	// GORM has returned, so the outcome below includes commit or rollback.
	// An error the callback produced means GORM rolled back; any other error is
	// a failed begin or commit, whose write result the caller must reconcile.
	switch {
	case err == nil:
		trace.end(telemetry.TxCommitted, nil)
	case callbackErr != nil && errors.Is(err, callbackErr):
		trace.end(telemetry.TxRolledBack, callbackErr)
	default:
		trace.end(telemetry.TxFailed, err)
	}
	if err == nil && s.hooks.failAfterCommit && write {
		return errors.New("forced failure after commit")
	}
	return err
}
