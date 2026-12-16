package usecase

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
)

// fakeStore is an in-memory port double with the same contract as the adapter:
// one lock, all-or-nothing writes, no persistence across instances.
type fakeStore struct {
	state      domain.LedgerState
	receipts   map[string]domain.Receipt
	clockSeq   int            // stand-in for a monotonic created_at
	insertedAt map[string]int // persisted insertion order, like created_at
	writes     int            // number of transactions that reached commit
	failInTx   error          // forces a failure inside the transaction, before any commit
	ledgerSeen string
}

type fakeTx struct {
	st         *fakeStore
	next       domain.LedgerState
	receipt    map[string]domain.Receipt
	insertedAt map[string]int // insertion order, like a monotonic created_at
}

func seedState(day string) domain.LedgerState {
	return domain.LedgerState{
		Revision: 7, BusinessDay: day,
		Accounts: []domain.Account{
			{ID: "bank-1", Serial: 2, Label: "Ngân hàng", Type: "bank", OpeningBalance: 20350000},
			{ID: "wallet-1", Serial: 3, Label: "Ví điện tử", Type: "ewallet", OpeningBalance: 2120000},
		},
		Categories: []domain.Category{{ID: "e101", Type: "expense", Order: 0}},
	}
}

func newFakeStore(day string) *fakeStore { return &fakeStore{state: seedState(day)} }

func (f *fakeStore) InLedgerTx(ctx context.Context, ledgerID string, write bool, fn func(LedgerTx) error) error {
	f.ledgerSeen = ledgerID
	if ledgerID == "missing" {
		return ErrLedgerNotFound
	}
	tx := &fakeTx{st: f, next: f.state, receipt: map[string]domain.Receipt{}}
	tx.insertedAt = map[string]int{}
	for id, at := range f.insertedAt {
		tx.insertedAt[id] = at
	}
	if write {
		tx.next.Transactions = append([]domain.Transaction(nil), f.state.Transactions...)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if write {
		f.writes++
		f.state = tx.next
		if f.receipts == nil {
			f.receipts = map[string]domain.Receipt{}
		}
		for k, r := range tx.receipt {
			f.receipts[k] = r
		}
		f.insertedAt = tx.insertedAt
	}
	return nil
}

func (t *fakeTx) Ledger(context.Context) (int64, string, error) {
	return t.next.Revision, t.next.BusinessDay, nil
}
func (t *fakeTx) Accounts(context.Context) ([]domain.Account, error) {
	return t.next.Accounts, nil
}
func (t *fakeTx) Categories(context.Context) ([]domain.Category, error) {
	return t.next.Categories, nil
}

// Transactions mimics the adapter's canonical read order: date descending, then
// newest inserted first, then id ascending. It deliberately differs from the
// insertion order the use case wrote a moment earlier.
func (t *fakeTx) Transactions(context.Context) ([]domain.Transaction, error) {
	rows := make([]domain.Transaction, len(t.next.Transactions))
	copy(rows, t.next.Transactions)
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch {
		case a.Date != b.Date:
			return a.Date > b.Date
		case t.insertedAt[a.ID] != t.insertedAt[b.ID]:
			return t.insertedAt[a.ID] > t.insertedAt[b.ID] // newest first
		default:
			return a.ID < b.ID
		}
	})
	return rows, nil
}

func (t *fakeTx) Receipt(_ context.Context, key string) (*domain.Receipt, error) {
	if r, ok := t.st.receipts[key]; ok {
		r := r
		return &r, nil
	}
	return nil, nil
}
func (t *fakeTx) InsertTransaction(_ context.Context, row domain.Transaction) error {
	t.next.Transactions = append(t.next.Transactions, row)
	t.st.clockSeq++
	t.insertedAt[row.ID] = t.st.clockSeq
	return nil
}
func (t *fakeTx) Advance(_ context.Context, revision int64, day string) error {
	if t.st.failInTx != nil {
		return t.st.failInTx
	}
	t.next.Revision, t.next.BusinessDay = revision, day
	return nil
}
func (t *fakeTx) InsertReceipt(_ context.Context, key string, r domain.Receipt) error {
	t.receipt[key] = r
	return nil
}

func fixedClock(day string) Clock {
	return func(context.Context) time.Time {
		t, _ := time.Parse("2006-01-02", day)
		return t.In(domain.Location)
	}
}

func command(id string) domain.TransferCommand {
	return domain.TransferCommand{ID: id, Kind: "transfer", Amount: 250000, Account: "bank-1", Target: "wallet-1", Date: "2026-12-16", Fee: 1000, FeeCategory: "e101", Note: "synthetic"}
}

func int64p(v int64) *int64 { return &v }
func strp(v string) *string { return &v }

func TestCreateTransferCommitsEntryRevisionDayAndReceiptTogether(t *testing.T) {
	store := newFakeStore("2026-12-16")
	svc := NewService(store, fixedClock("2026-12-17"))
	key := "k-1"
	opt := TransferOptions{ExpectedRevision: int64p(7), IdempotencyKey: &key}
	out, err := svc.CreateTransfer(context.Background(), "ledger-A", command("tx-1"), opt)
	if err != nil || !out.Committed || !out.Result.OK {
		t.Fatalf("commit failed: out=%+v err=%v", out, err)
	}
	if store.ledgerSeen != "ledger-A" {
		t.Fatalf("use case acted on ledger %q", store.ledgerSeen)
	}
	if out.Result.Data.Revision != 8 || out.Result.Data.BusinessDay != "2026-12-17" {
		t.Fatalf("snapshot = rev %d day %s", out.Result.Data.Revision, out.Result.Data.BusinessDay)
	}
	if len(store.state.Transactions) != 1 || store.state.Revision != 8 || store.state.BusinessDay != "2026-12-17" {
		t.Fatalf("store state = %+v", store.state)
	}
	if store.writes != 1 {
		t.Fatalf("writes = %d, want exactly one transaction", store.writes)
	}
	if !strings.HasPrefix(string(out.Body), `{"ok":true,"data":{"version":"v1","revision":8`) {
		t.Fatalf("body = %s", out.Body)
	}
}

func TestStaleRevisionRejectsWithoutWriting(t *testing.T) {
	store := newFakeStore("2026-12-16")
	svc := NewService(store, fixedClock("2026-12-17"))
	out, err := svc.CreateTransfer(context.Background(), "L", command("tx-1"), TransferOptions{ExpectedRevision: int64p(6)})
	if err != nil || out.Committed || out.Result.OK {
		t.Fatalf("stale write accepted: out=%+v err=%v", out, err)
	}
	if out.Result.Error.Code != "CONFLICT" || out.ConflictKind != "revision" || out.RejectedRevision != 7 {
		t.Fatalf("outcome = %+v", out)
	}
	if string(out.Body) != `{"ok":false,"error":{"code":"CONFLICT","message":"`+domain.MsgStaleRevision+`"}}` {
		t.Fatalf("stale revision body = %q", out.Body)
	}
	if store.writes != 0 || len(store.state.Transactions) != 0 || store.state.Revision != 7 {
		t.Fatalf("stale write changed the store: %+v", store.state)
	}
}

func TestBusinessRejectionsWriteNothing(t *testing.T) {
	cases := map[string]func(*domain.TransferCommand){
		"archived source":  func(c *domain.TransferCommand) { c.Account = "gone" },
		"foreign target":   func(c *domain.TransferCommand) { c.Target = "other-ledger-wallet" },
		"same account":     func(c *domain.TransferCommand) { c.Target = "bank-1" },
		"bad fee category": func(c *domain.TransferCommand) { c.FeeCategory = "nope" },
		"bad date":         func(c *domain.TransferCommand) { c.Date = "2026-13-01" },
		"zero amount":      func(c *domain.TransferCommand) { c.Amount = 0 },
		"negative fee":     func(c *domain.TransferCommand) { c.Fee = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore("2026-12-16")
			svc := NewService(store, fixedClock("2026-12-17"))
			cmd := command("tx-1")
			mutate(&cmd)
			key := "k"
			out, err := svc.CreateTransfer(context.Background(), "L", cmd, TransferOptions{IdempotencyKey: &key})
			if err != nil || out.Committed || out.Result.OK {
				t.Fatalf("rejected command reported success: out=%+v err=%v", out, err)
			}
			if out.Result.Error.Code != "VALIDATION_FAILED" || out.Replay {
				t.Fatalf("outcome = %+v", out)
			}
			// A rejection must carry a real envelope: an empty body is an uncertain write for the client.
			if want := `{"ok":false,"error":{"code":"VALIDATION_FAILED","message":"` + out.Result.Error.Message + `"}}`; string(out.Body) != want {
				t.Fatalf("rejection body = %q, want %q", out.Body, want)
			}
			if store.writes != 0 || store.state.Revision != 7 || store.state.BusinessDay != "2026-12-16" {
				t.Fatalf("rejected command changed the store: %+v", store.state)
			}
		})
	}
}

func TestIdempotentReplayAndKeyReuse(t *testing.T) {
	store := newFakeStore("2026-12-16")
	svc := NewService(store, fixedClock("2026-12-16"))
	key := "same-key"
	first, err := svc.CreateTransfer(context.Background(), "L", command("tx-1"), TransferOptions{IdempotencyKey: &key})
	if err != nil || !first.Committed {
		t.Fatalf("first: %+v %v", first, err)
	}
	// The client retries after a lost reply, with a stale precondition on purpose.
	replay, err := svc.CreateTransfer(context.Background(), "L", command("tx-1"), TransferOptions{ExpectedRevision: int64p(7), IdempotencyKey: &key})
	if err != nil || !replay.Replay || !replay.Result.OK || replay.Committed {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	if string(replay.Body) != string(first.Body) {
		t.Fatalf("replay body differs:\n%s\n%s", first.Body, replay.Body)
	}
	if store.writes != 1 || len(store.state.Transactions) != 1 || store.state.Revision != 8 {
		t.Fatalf("replay re-executed: writes=%d state=%+v", store.writes, store.state)
	}

	changed := command("tx-1")
	changed.Amount++
	out, err := svc.CreateTransfer(context.Background(), "L", changed, TransferOptions{IdempotencyKey: &key})
	if err != nil || out.Result.OK || out.Committed || out.Replay {
		t.Fatalf("key reuse: %+v %v", out, err)
	}
	if out.Result.Error.Code != "CONFLICT" || out.ConflictKind != "idempotency-key" || store.writes != 1 {
		t.Fatalf("key reuse outcome = %+v writes=%d", out, store.writes)
	}

	// The same key is scoped to another ledger: it is unknown there and may commit.
	other := newFakeStore("2026-12-16")
	svcB := NewService(other, fixedClock("2026-12-16"))
	outB, err := svcB.CreateTransfer(context.Background(), "L-B", command("tx-1"), TransferOptions{IdempotencyKey: &key})
	if err != nil || !outB.Committed {
		t.Fatalf("same key in another ledger: %+v %v", outB, err)
	}
}

func TestSnapshotIgnoresClockAndEqualsCommandResultAtSameRevision(t *testing.T) {
	store := newFakeStore("2026-12-16")
	svc := NewService(store, fixedClock("2026-12-16"))
	out, err := svc.CreateTransfer(context.Background(), "L", command("tx-1"), TransferOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A later read happens after a business-day rollover: same revision, same bytes.
	svcLater := NewService(store, fixedClock("2030-01-01"))
	_, read, err := svcLater.Snapshot(context.Background(), "L")
	if err != nil {
		t.Fatal(err)
	}
	if string(read) != string(out.Body[len(`{"ok":true,"data":`):len(out.Body)-1]) {
		t.Fatalf("same revision differs between command result and later read:\n%s\n%s", out.Body, read)
	}
}

func TestStoreFailuresAreClassifiedAndWriteNothing(t *testing.T) {
	store := newFakeStore("2026-12-16")
	store.failInTx = errors.New("forced failure inside transaction")
	svc := NewService(store, fixedClock("2026-12-16"))
	out, err := svc.CreateTransfer(context.Background(), "L", command("tx-1"), TransferOptions{})
	var storeErr *StoreError
	if !errors.As(err, &storeErr) || out.Committed || out.Result.OK {
		t.Fatalf("store failure not classified: out=%+v err=%v", out, err)
	}
	if store.state.Revision != 7 || len(store.state.Transactions) != 0 {
		t.Fatalf("failed write changed the store: %+v", store.state)
	}

	missing, err := svc.CreateTransfer(context.Background(), "missing", command("tx-1"), TransferOptions{})
	if err != nil || missing.Result.Error == nil || missing.Result.Error.Code != "NOT_FOUND" {
		t.Fatalf("missing ledger: %+v %v", missing, err)
	}
}

func TestLostCommitAcknowledgementIsUncertainNeverRetried(t *testing.T) {
	committed := newFakeStore("2026-12-16")
	lost := &lostAckStore{fakeStore: committed}
	svc := NewService(lost, fixedClock("2026-12-16"))
	key := "k"
	out, err := svc.CreateTransfer(context.Background(), "L", command("tx-1"), TransferOptions{IdempotencyKey: &key})
	var uncertain *UncertainError
	// The write did commit, but the reply was lost: the outcome must be reported as
	// uncertain, never as success and never as a safe failure that invites a blind retry.
	if !errors.As(err, &uncertain) || out.Committed || out.Result.OK {
		t.Fatalf("lost acknowledgement: out=%+v err=%v", out, err)
	}
	if lost.calls != 1 || committed.writes != 1 || committed.state.Revision != 8 {
		t.Fatalf("calls=%d writes=%d state=%+v", lost.calls, committed.writes, committed.state)
	}
	var storeErr *StoreError
	if errors.As(err, &storeErr) {
		t.Fatal("uncertain outcome must not be classified as a definite store failure")
	}
}

// lostAckStore commits and then reports an error, like a connection dropped after COMMIT.
type lostAckStore struct {
	*fakeStore
	calls int
}

func (l *lostAckStore) InLedgerTx(ctx context.Context, ledgerID string, write bool, fn func(LedgerTx) error) error {
	l.calls++
	committed := false
	err := l.fakeStore.InLedgerTx(ctx, ledgerID, write, func(tx LedgerTx) error {
		if err := fn(tx); err != nil {
			return err
		}
		committed = true
		return nil
	})
	if err == nil && committed && write {
		return errors.New("connection lost at commit acknowledgement")
	}
	return err
}

// TestCommandResponseUsesCanonicalPersistedOrder guards the same-revision
// contract: the response is read back in the database order, not the append order.
func TestCommandResponseUsesCanonicalPersistedOrder(t *testing.T) {
	store := newFakeStore("2026-12-16")
	// Two older rows on the same date, ids in this order; the new row shares their date
	// but is written last, so the persisted order puts it first.
	store.state.Transactions = []domain.Transaction{
		{ID: "old-a", Kind: domain.KindExpense, AccountID: "bank-1", Amount: -100, Date: "2026-12-10"},
		{ID: "old-b", Kind: domain.KindExpense, AccountID: "bank-1", Amount: -200, Date: "2026-12-10"},
	}
	svc := NewService(store, fixedClock("2026-12-16"))
	cmd := command("tx-new")
	cmd.Date = "2026-12-10"
	out, err := svc.CreateTransfer(context.Background(), "L", cmd, TransferOptions{})
	if err != nil || !out.Committed {
		t.Fatalf("commit: %v %v", out, err)
	}
	got := make([]string, 0, 3)
	for _, row := range out.Result.Data.Transactions {
		got = append(got, row.ID)
	}
	want := []string{"tx-new", "old-a", "old-b"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("response order = %v, want persisted order %v", got, want)
	}
	_, read, err := svc.Snapshot(context.Background(), "L")
	if err != nil {
		t.Fatal(err)
	}
	if string(read) != string(out.Body[len(`{"ok":true,"data":`):len(out.Body)-1]) {
		t.Fatalf("command response and later read differ:\n%s\n%s", out.Body, read)
	}
}
