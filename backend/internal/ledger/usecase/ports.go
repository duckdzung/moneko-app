// Package usecase orchestrates ledger reads and writes. It owns the narrow
// persistence port; the PostgreSQL adapter implements the transaction mechanics.
// This package imports no Gin, GORM or telemetry SDK.
package usecase

import (
	"context"
	"errors"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
)

// ErrLedgerNotFound reports that the principal has no ledger to act on.
var ErrLedgerNotFound = errors.New("ledger not found")

// ErrUncertain reports that the write may or may not be committed (for example a
// lost connection at commit). Callers must reconcile; never retry blindly.
var ErrUncertain = errors.New("ledger write outcome uncertain")

// LedgerTx is the view of one ledger inside one database transaction.
type LedgerTx interface {
	// Ledger returns the stored revision and business day.
	Ledger(ctx context.Context) (revision int64, businessDay string, err error)
	Accounts(ctx context.Context) ([]domain.Account, error)
	Categories(ctx context.Context) ([]domain.Category, error)
	Transactions(ctx context.Context) ([]domain.Transaction, error)
	// Receipt returns the stored outcome for key, or nil when the key is unknown.
	Receipt(ctx context.Context, key string) (*domain.Receipt, error)
	InsertTransaction(ctx context.Context, row domain.Transaction) error
	// Advance sets the next revision and the business day of this write.
	Advance(ctx context.Context, revision int64, businessDay string) error
	InsertReceipt(ctx context.Context, key string, receipt domain.Receipt) error
}

// Store runs a function inside one database transaction for one ledger.
//   - write=true: the ledger root row is locked (FOR UPDATE) before fn runs, and
//     everything fn writes commits together only if fn returns nil.
//   - write=false: one consistent read-only snapshot; writes must fail.
//
// Any error from fn rolls back. The context must be the request context.
type Store interface {
	InLedgerTx(ctx context.Context, ledgerID string, write bool, fn func(LedgerTx) error) error
}

// Clock supplies the current instant; tests pass a fixed one.
type Clock func(ctx context.Context) time.Time

// Options are the isolated draft contract extension. Both fields are optional;
// the shipped web client sends neither.
type TransferOptions struct {
	// ExpectedRevision rejects a stale edit with CONFLICT when the stored revision differs.
	ExpectedRevision *int64
	// IdempotencyKey is ledger-scoped: a matching key replays the stored outcome
	// without re-executing; the same key with a different command rejects without a write.
	IdempotencyKey *string
}

// Outcome is the classified result of one command attempt.
type Outcome struct {
	// Result is always set: the v1 CommandResult envelope.
	Result domain.CommandResult
	// Body is the exact serialized envelope (also stored for idempotent replay).
	Body []byte
	// Replay is true when a known key returned its stored outcome.
	Replay bool
	// ConflictKind is "revision" or "idempotency-key" for a CONFLICT, else "".
	ConflictKind string
	// Revision is the stored revision when the command was rejected as stale.
	RejectedRevision int64
	// Committed is true when the write transaction committed.
	Committed bool
}

// Error is a store failure that definitely did not write (rolled back).
type StoreError struct{ Err error }

func (e *StoreError) Error() string { return "ledger store failure: " + e.Err.Error() }
func (e *StoreError) Unwrap() error { return e.Err }

// UncertainError means the commit result is unknown; the caller must reconcile.
type UncertainError struct{ Err error }

func (e *UncertainError) Error() string { return "ledger commit outcome uncertain: " + e.Err.Error() }
func (e *UncertainError) Unwrap() error { return e.Err }
