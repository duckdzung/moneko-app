package postgres

import (
	"context"
	"errors"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
	"github.com/duckdzung/moneko-app/backend/internal/ledger/usecase"
	"gorm.io/gorm"
)

var errReadOnly = errors.New("ledger transaction is read-only")

// ledgerTx is the only handle a use case may use inside its transaction.
// Every statement is scoped by ledger_id; the use case never sees *gorm.DB.
type ledgerTx struct {
	tx          *gorm.DB
	write       bool
	ledgerID    string
	hooks       *testHooks
	revision    int64
	businessDay string
}

var _ usecase.LedgerTx = (*ledgerTx)(nil)

func (l *ledgerTx) Ledger(context.Context) (int64, string, error) {
	return l.revision, l.businessDay, nil
}

type accountRow struct {
	ID             string
	Serial         int64
	Label          string
	Type           string
	OpeningBalance int64
	Icon           string
	Tone           string
	Note           string
	Archived       bool
}

func (l *ledgerTx) Accounts(ctx context.Context) ([]domain.Account, error) {
	var rows []accountRow
	err := l.tx.WithContext(ctx).Raw(`SELECT id, serial, label, type, opening_balance, icon, tone, note, archived
		FROM accounts WHERE ledger_id = ?::uuid`, l.ledgerID).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]domain.Account, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.Account{
			ID: r.ID, Serial: r.Serial, Label: r.Label, Type: r.Type,
			OpeningBalance: r.OpeningBalance, Icon: r.Icon, Tone: r.Tone, Note: r.Note,
			Archived: r.Archived,
		})
	}
	return out, nil
}

type categoryRow struct {
	ID       string
	Type     string
	ParentID *string
	Value    string
	Icon     string
	Tone     string
	Order    int64
	Archived bool
}

func (l *ledgerTx) Categories(ctx context.Context) ([]domain.Category, error) {
	var rows []categoryRow
	err := l.tx.WithContext(ctx).Raw(`SELECT id, type, parent_id, value, icon, tone, "order", archived
		FROM categories WHERE ledger_id = ?::uuid`, l.ledgerID).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]domain.Category, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.Category{
			ID: r.ID, Type: r.Type, ParentID: r.ParentID, Value: r.Value,
			Icon: r.Icon, Tone: r.Tone, Order: r.Order, Archived: r.Archived,
		})
	}
	return out, nil
}

type entryRow struct {
	ID            string
	Kind          string
	AccountID     string
	TargetID      *string
	CategoryID    *string
	FeeCategoryID *string
	Amount        int64
	Fee           int64
	Note          string
	Name          string
	Icon          string
	EntryDate     string
}

func (l *ledgerTx) Transactions(ctx context.Context) ([]domain.Transaction, error) {
	var rows []entryRow
	err := l.tx.WithContext(ctx).Raw(`SELECT id, kind, account_id, target_id, category_id, fee_category_id, amount, fee, name, icon, note,
		to_char(entry_date, 'YYYY-MM-DD') AS entry_date
		FROM entries WHERE ledger_id = ?::uuid
		ORDER BY entry_date DESC, created_at DESC, id ASC`, l.ledgerID).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]domain.Transaction, 0, len(rows))
	for _, r := range rows {
		t := domain.Transaction{
			ID: r.ID, Name: r.Name, Icon: r.Icon, Kind: domain.Kind(r.Kind),
			AccountID: r.AccountID, TargetID: r.TargetID,
			CategoryID: r.CategoryID, Amount: r.Amount, Note: r.Note, Date: r.EntryDate,
		}
		if t.Kind == domain.KindTransfer {
			source := r.AccountID
			fee := r.Fee // always present for a transfer, including an explicit 0
			t.SourceID = &source
			t.Fee = &fee
			t.FeeCategoryID = r.FeeCategoryID
		} else {
			t.TargetID = nil
		}
		out = append(out, t)
	}
	return out, nil
}

func (l *ledgerTx) writable() error {
	if !l.write {
		return errReadOnly
	}
	return nil
}

func (l *ledgerTx) Receipt(ctx context.Context, key string) (*domain.Receipt, error) {
	var rows []struct {
		CommandHash string
		Revision    int64
		Response    []byte
	}
	err := l.tx.WithContext(ctx).Raw(`SELECT command_hash, revision, response
		FROM command_receipts WHERE ledger_id = ?::uuid AND idempotency_key = ?`, l.ledgerID, key).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &domain.Receipt{CommandHash: rows[0].CommandHash, Revision: rows[0].Revision, Response: rows[0].Response}, nil
}

func (l *ledgerTx) InsertTransaction(ctx context.Context, t domain.Transaction) error {
	if err := l.writable(); err != nil {
		return err
	}
	// Explicit values for every column, including zero fee and an empty note:
	// struct updates skip zero values by default, plain INSERT does not.
	result := l.tx.WithContext(ctx).Exec(`INSERT INTO entries
		(ledger_id, id, kind, account_id, target_id, category_id, fee_category_id, amount, fee, name, icon, note, entry_date)
		VALUES (?::uuid, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::date)`,
		l.ledgerID, t.ID, string(t.Kind), t.AccountID, t.TargetID, t.CategoryID, t.FeeCategoryID,
		t.Amount, feeValue(t), t.Name, t.Icon, t.Note, t.Date)
	if result.Error != nil {
		return result.Error
	}
	if l.hooks.failAfterInsert {
		return errors.New("forced failure after entry insert")
	}
	return nil
}

func feeValue(t domain.Transaction) int64 {
	if t.Fee == nil {
		return 0
	}
	return *t.Fee
}

func (l *ledgerTx) Advance(ctx context.Context, revision int64, businessDay string) error {
	if err := l.writable(); err != nil {
		return err
	}
	return l.tx.WithContext(ctx).Exec(`UPDATE ledgers SET revision = ?, business_day = ?::date WHERE id = ?::uuid`,
		revision, businessDay, l.ledgerID).Error
}

func (l *ledgerTx) InsertReceipt(ctx context.Context, key string, r domain.Receipt) error {
	if err := l.writable(); err != nil {
		return err
	}
	return l.tx.WithContext(ctx).Exec(`INSERT INTO command_receipts (ledger_id, idempotency_key, command_hash, revision, response)
		VALUES (?::uuid, ?, ?, ?, ?)`, l.ledgerID, key, r.CommandHash, r.Revision, r.Response).Error
}
