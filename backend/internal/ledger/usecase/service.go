package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
)

// DefaultTimeout bounds one command, including lock wait and commit.
const DefaultTimeout = 5 * time.Second

// Service reads and writes one ledger per principal. ledgerID must come from the
// authenticated identity, never from the request body.
type Service struct {
	store   Store
	clock   Clock
	timeout time.Duration
}

func NewService(store Store, clock Clock) *Service {
	return &Service{store: store, clock: clock, timeout: DefaultTimeout}
}

func failure(code domain.Code, message string) domain.CommandResult {
	return domain.CommandResult{OK: false, Error: &domain.ApiError{Code: string(code), Message: message}}
}

func (s *Service) load(ctx context.Context, tx LedgerTx) (domain.LedgerState, error) {
	var st domain.LedgerState
	var err error
	if st.Revision, st.BusinessDay, err = tx.Ledger(ctx); err != nil {
		return st, err
	}
	if st.Accounts, err = tx.Accounts(ctx); err != nil {
		return st, err
	}
	if st.Categories, err = tx.Categories(ctx); err != nil {
		return st, err
	}
	if st.Transactions, err = tx.Transactions(ctx); err != nil {
		return st, err
	}
	domain.SortAccounts(st.Accounts)
	domain.SortCategories(st.Categories)
	return st, nil
}

func snapshotOf(st domain.LedgerState) domain.Snapshot {
	// The business day is the value stored with this revision, never the clock:
	// equal revisions therefore produce equal snapshots across a day rollover.
	// Arrays are never null on the wire, with or without rows.
	categories := st.Categories
	if categories == nil {
		categories = []domain.Category{}
	}
	accounts := st.Accounts
	if accounts == nil {
		accounts = []domain.Account{}
	}
	transactions := st.Transactions
	if transactions == nil {
		transactions = []domain.Transaction{}
	}
	rules := []domain.Rule{}
	budgets := []domain.BudgetSeries{}
	recurringErrors := []domain.RecurringError{}
	return domain.Snapshot{
		Version:         domain.APIVersion,
		Revision:        st.Revision,
		BusinessDay:     st.BusinessDay,
		Accounts:        accounts,
		Categories:      categories,
		Transactions:    transactions,
		Rules:           rules,
		Budgets:         budgets,
		RecurringErrors: recurringErrors,
		Balances:        domain.BalancesOf(st),
		Totals:          domain.TotalsOf(st),
	}
}

// Snapshot reads one consistent snapshot and returns it with its exact serialization.
func (s *Service) Snapshot(ctx context.Context, ledgerID string) (domain.Snapshot, []byte, error) {
	var snap domain.Snapshot
	err := s.store.InLedgerTx(ctx, ledgerID, false, func(tx LedgerTx) error {
		st, err := s.load(ctx, tx)
		if err != nil {
			return err
		}
		snap = snapshotOf(st)
		return nil
	})
	if err != nil {
		return domain.Snapshot{}, nil, err
	}
	body, err := domain.Marshal(snap)
	if err != nil {
		return domain.Snapshot{}, nil, &StoreError{Err: err}
	}
	return snap, body, nil
}

// CreateTransfer applies one transfer-with-fee inside a single transaction that
// holds the ledger lock: receipt lookup, revision precondition, validation, the
// entry, the revision and the receipt all commit or roll back together.
// It returns an Outcome for every classified result; a non-nil error means the
// store failed (never partially committed) or the commit outcome is uncertain.
func (s *Service) CreateTransfer(ctx context.Context, ledgerID string, cmd domain.TransferCommand, opt TransferOptions) (Outcome, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	out := Outcome{Result: failure(domain.CodeInternal, domain.MsgInternal)}
	commitRequested := false // true once fn returned nil and asked to commit
	key := ""
	if opt.IdempotencyKey != nil {
		key = *opt.IdempotencyKey
	}
	commandHash := commandFingerprint(cmd)

	abort := errors.New("ledger command aborted")
	err := s.store.InLedgerTx(ctx, ledgerID, true, func(tx LedgerTx) error {
		// 1. A known key is answered before any revision check.
		if key != "" {
			stored, err := tx.Receipt(ctx, key)
			if err != nil {
				return err
			}
			if stored != nil {
				if stored.CommandHash != commandHash {
					out.Result = failure(domain.CodeConflict, domain.MsgKeyMismatch)
					out.ConflictKind = "idempotency-key"
					return abort
				}
				// Body is authoritative for a replay (byte-identical to the original reply).
				out.Result = domain.CommandResult{OK: true}
				out.Body = append([]byte(nil), stored.Response...)
				out.Replay = true
				return abort // nothing to write; the rollback is a no-op
			}
		}

		// 2. Load and check the revision precondition under the ledger lock.
		st, err := s.load(ctx, tx)
		if err != nil {
			return err
		}
		if opt.ExpectedRevision != nil && *opt.ExpectedRevision != st.Revision {
			out.Result = failure(domain.CodeConflict, domain.MsgStaleRevision)
			out.ConflictKind = "revision"
			out.RejectedRevision = st.Revision
			return abort
		}

		// 3. Pure domain rules against this ledger only.
		row, ruleErr := domain.CreateTransfer(cmd, st)
		if ruleErr != nil {
			out.Result = failure(ruleErr.Code, ruleErr.Message)
			return abort
		}

		// 4. Persist entry, revision, business day and receipt in this transaction.
		nextRevision := st.Revision + 1
		nextDay := domain.BusinessDay(s.clock(ctx))
		if err := tx.InsertTransaction(ctx, row); err != nil {
			return err
		}
		if err := tx.Advance(ctx, nextRevision, nextDay); err != nil {
			return err
		}
		// The response is built from the canonical persisted order inside the
		// same transaction, exactly as a later read sees it. The in-memory
		// append above is not the database order (date desc, created_at, id).
		persisted, err := tx.Transactions(ctx)
		if err != nil {
			return err
		}
		if !containsTransaction(persisted, cmd.ID) {
			return errors.New("ledger transaction did not persist the entry")
		}
		next := st
		next.Revision = nextRevision
		next.BusinessDay = nextDay
		next.Transactions = persisted
		snap := snapshotOf(next)
		body, err := domain.Marshal(domain.CommandResult{OK: true, Data: &snap})
		if err != nil {
			return err
		}
		if key != "" {
			if err := tx.InsertReceipt(ctx, key, domain.Receipt{CommandHash: commandHash, Revision: nextRevision, Response: body}); err != nil {
				return err
			}
		}
		out.Result = domain.CommandResult{OK: true, Data: &snap}
		out.Body = body
		commitRequested = true
		return nil
	})

	switch {
	case err == nil:
		out.Committed = true
		return out, nil
	case errors.Is(err, abort):
		return envelope(out), nil // rejected or replayed; rolled back without writing
	case errors.Is(err, ErrLedgerNotFound):
		out.Result = failure(domain.CodeNotFound, domain.MsgNotFound)
		return envelope(out), nil
	case commitRequested:
		// fn asked to commit; an error after that point may be a lost commit acknowledgement.
		return failed(out), &UncertainError{Err: err}
	default:
		return failed(out), &StoreError{Err: err}
	}
}

// envelope serializes a rejection so the client always receives a valid
// CommandResult; an empty body would be treated as an uncertain write.
func envelope(out Outcome) Outcome {
	if out.Body == nil {
		body, err := domain.Marshal(out.Result)
		if err != nil {
			return failed(out)
		}
		out.Body = body
	}
	return out
}

// failed clears any success envelope built before the store failed, so an
// outcome paired with a non-nil error is never mistaken for a success.
func failed(out Outcome) Outcome {
	out.Result = failure(domain.CodeInternal, domain.MsgInternal)
	out.Body = nil
	out.Committed = false
	return out
}

// String keeps logs and test output free of snapshot content.
func (o Outcome) String() string {
	return fmt.Sprintf("Outcome{ok=%v replay=%v committed=%v conflict=%q}", o.Result.OK, o.Replay, o.Committed, o.ConflictKind)
}

func containsTransaction(rows []domain.Transaction, id string) bool {
	for _, t := range rows {
		if t.ID == id {
			return true
		}
	}
	return false
}

// commandFingerprint identifies the command content for idempotency comparison.
func commandFingerprint(cmd domain.TransferCommand) string {
	b, _ := domain.Marshal(cmd)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
