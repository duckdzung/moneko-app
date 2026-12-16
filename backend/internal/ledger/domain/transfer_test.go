package domain

import (
	"strings"
	"testing"
	"time"
)

func parseUTC(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func seed() LedgerState {
	root := func(id string) *string { return &id }
	day := "2026-12-16"
	return LedgerState{
		Revision:    3,
		BusinessDay: day,
		Accounts: []Account{
			{ID: "cash-1", Serial: 1, Label: "Tiền mặt", Type: "cash", OpeningBalance: 1630000, Icon: "Banknote", Tone: "green"},
			{ID: "bank-1", Serial: 2, Label: "Ngân hàng", Type: "bank", OpeningBalance: 20350000, Icon: "Landmark", Tone: "blue"},
			{ID: "wallet-1", Serial: 3, Label: "Ví điện tử", Type: "ewallet", OpeningBalance: 2120000, Icon: "Smartphone", Tone: "oat"},
		},
		Categories: []Category{
			{ID: "e10", Type: "expense", Value: "Chi tiêu khác", Order: 9},
			{ID: "e101", Type: "expense", ParentID: root("e10"), Value: "Phí tài chính", Order: 0},
			{ID: "e102", Type: "expense", ParentID: root("e10"), Value: "Khác", Order: 1},
			{ID: "i01", Type: "income", Value: "Công việc", Order: 0},
			{ID: "i011", Type: "income", ParentID: root("i01"), Value: "Lương", Order: 0},
		},
		Transactions: []Transaction{
			{ID: "seed-tx-1", Name: "Đồ uống", Icon: "Coffee", Kind: KindExpense, AccountID: "cash-1", CategoryID: root("e012"), Amount: -45000, Note: "Cà phê sáng", Date: "2026-12-04"},
			{ID: "seed-tx-2", Name: "Bữa ăn", Icon: "Utensils", Kind: KindExpense, AccountID: "cash-1", CategoryID: root("e011"), Amount: -85000, Note: "Ăn trưa", Date: "2026-12-04"},
			{ID: "seed-tx-3", Name: "Thời trang", Icon: "ShoppingBag", Kind: KindExpense, AccountID: "bank-1", CategoryID: root("e041"), Amount: -350000, Date: "2026-12-03"},
			{ID: "seed-tx-4", Name: "Di chuyển", Icon: "Car", Kind: KindExpense, AccountID: "wallet-1", CategoryID: root("e03"), Amount: -120000, Date: "2026-12-02"},
			{ID: "seed-tx-5", Name: "Lương", Icon: "Briefcase", Kind: KindIncome, AccountID: "bank-1", CategoryID: root("i011"), Amount: 20000000, Note: "Lương tháng 12", Date: "2026-12-01"},
		},
	}
}

func validCommand() TransferCommand {
	return TransferCommand{ID: "tx-100", Kind: "transfer", Amount: 100000, Account: "bank-1", Target: "wallet-1", Date: "2026-12-16", Fee: 5000, FeeCategory: "e101", Note: "Nạp ví"}
}

func TestCreateTransferMatchesMockRules(t *testing.T) {
	st := seed()
	row, err := CreateTransfer(validCommand(), st)
	if err != nil {
		t.Fatalf("unexpected rejection: %v", err)
	}
	if row.Kind != KindTransfer || row.Amount != 100000 || *row.Fee != 5000 || *row.SourceID != "bank-1" || *row.TargetID != "wallet-1" || *row.FeeCategoryID != "e101" || row.Name != "Chuyển khoản" || row.Icon != "ArrowLeftRight" {
		t.Fatalf("row shape: %+v", row)
	}
	if row.CategoryID != nil {
		t.Fatalf("transfer must not carry categoryId: %+v", row)
	}
	if hasTransaction(st.Transactions, "tx-100") {
		t.Fatal("input state must not be mutated")
	}
	next := st
	next.Transactions = append(append([]Transaction(nil), st.Transactions...), row)
	got := map[string]int64{}
	for _, b := range BalancesOf(next) {
		got[b.Key] = b.Value
	}
	want := map[string]int64{"cash-1": 1500000, "bank-1": 39895000, "wallet-1": 2100000}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("balance %s = %d, want %d", id, got[id], w)
		}
	}
	if totals := TotalsOf(next); totals != (Totals{Income: 20000000, Expense: 605000}) {
		t.Errorf("totals = %+v", totals)
	}
}

func TestCreateTransferRejections(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*TransferCommand, *LedgerState)
		code    Code
		message string
	}{
		{"zero amount", func(c *TransferCommand, _ *LedgerState) { c.Amount = 0 }, CodeValidationFailed, MsgAmount},
		{"negative amount", func(c *TransferCommand, _ *LedgerState) { c.Amount = -5 }, CodeValidationFailed, MsgAmount},
		{"amount above safe integer", func(c *TransferCommand, _ *LedgerState) { c.Amount = MaxSafeInteger + 1 }, CodeValidationFailed, MsgAmount},
		{"impossible calendar date", func(c *TransferCommand, _ *LedgerState) { c.Date = "2026-02-30" }, CodeValidationFailed, MsgDate},
		{"year zero", func(c *TransferCommand, _ *LedgerState) { c.Date = "0000-01-01" }, CodeValidationFailed, MsgDate},
		{"non ISO date", func(c *TransferCommand, _ *LedgerState) { c.Date = "16/12/2026" }, CodeValidationFailed, MsgDate},
		{"unknown source", func(c *TransferCommand, _ *LedgerState) { c.Account = "nope" }, CodeValidationFailed, MsgSourceAccount},
		{"archived source", func(_ *TransferCommand, st *LedgerState) { st.Accounts[1].Archived = true }, CodeValidationFailed, MsgSourceAccount},
		{"same account", func(c *TransferCommand, _ *LedgerState) { c.Target = "bank-1" }, CodeValidationFailed, MsgTargetAccount},
		{"unknown target", func(c *TransferCommand, _ *LedgerState) { c.Target = "nope" }, CodeValidationFailed, MsgTargetAccount},
		{"archived target", func(_ *TransferCommand, st *LedgerState) { st.Accounts[2].Archived = true }, CodeValidationFailed, MsgTargetAccount},
		{"negative fee", func(c *TransferCommand, _ *LedgerState) { c.Fee = -1 }, CodeValidationFailed, MsgFee},
		{"amount plus fee unsafe", func(c *TransferCommand, _ *LedgerState) { c.Amount, c.Fee = MaxSafeInteger, 1 }, CodeValidationFailed, MsgFee},
		{"fee without category", func(c *TransferCommand, _ *LedgerState) { c.FeeCategory = "" }, CodeValidationFailed, MsgFeeCategory},
		{"fee with foreign category", func(c *TransferCommand, _ *LedgerState) { c.FeeCategory = "other-ledger-cat" }, CodeValidationFailed, MsgFeeCategory},
		{"fee with wrong type category", func(c *TransferCommand, _ *LedgerState) { c.FeeCategory = "i011" }, CodeValidationFailed, MsgFeeCategory},
		{"fee with archived category", func(_ *TransferCommand, st *LedgerState) { st.Categories[1].Archived = true }, CodeValidationFailed, MsgFeeCategory},
		{"fee with archived parent", func(_ *TransferCommand, st *LedgerState) { st.Categories[0].Archived = true }, CodeValidationFailed, MsgFeeCategory},
		{"duplicate id", func(c *TransferCommand, _ *LedgerState) { c.ID = "seed-tx-1" }, CodeConflict, MsgDuplicateID},
		{"reserved recurring id", func(c *TransferCommand, _ *LedgerState) { c.ID = "recurring:x" }, CodeConflict, MsgDuplicateID},
		{"duplicate id wins over invalid amount", func(c *TransferCommand, _ *LedgerState) { c.ID = "seed-tx-1"; c.Amount = 0 }, CodeConflict, MsgDuplicateID},
		{"other kind", func(c *TransferCommand, _ *LedgerState) { c.Kind = "expense" }, CodeValidationFailed, MsgUnsupportedKind},
		{"exposure bound", func(_ *TransferCommand, st *LedgerState) { st.Accounts[0].OpeningBalance = MaxSafeInteger }, CodeValidationFailed, MsgPrecision},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := seed()
			cmd := validCommand()
			tc.mutate(&cmd, &st)
			row, err := CreateTransfer(cmd, st)
			if err == nil {
				t.Fatalf("expected rejection, got row %+v", row)
			}
			if err.Code != tc.code || err.Message != tc.message {
				t.Fatalf("got %v, want %s/%s", err, tc.code, tc.message)
			}
		})
	}
}

func TestZeroFeeAndBoundaryAmounts(t *testing.T) {
	st := seed()
	cmd := validCommand()
	cmd.Fee, cmd.FeeCategory, cmd.Note = 0, "", ""
	row, err := CreateTransfer(cmd, st)
	if err != nil {
		t.Fatalf("zero fee rejected: %v", err)
	}
	if row.Fee == nil || *row.Fee != 0 || row.FeeCategoryID != nil {
		t.Fatalf("zero fee must persist as explicit 0 without category: %+v", row)
	}
	// The largest transfer that still satisfies the conservative exposure bound.
	cmd = validCommand()
	cmd.Amount, cmd.Fee = (MaxSafeInteger-44700000)/2, 0
	if _, err := CreateTransfer(cmd, st); err != nil {
		t.Fatalf("boundary transfer rejected: %v", err)
	}
	cmd.Amount++
	if _, err := CreateTransfer(cmd, st); err == nil || err.Message != MsgPrecision {
		t.Fatalf("expected precision rejection, got %v", err)
	}
}

func TestValidDateAndID(t *testing.T) {
	for _, ok := range []string{"2026-12-16", "2024-02-29", "1999-01-31", "1975-06-15"} {
		if !ValidDate(ok) {
			t.Errorf("ValidDate(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "2026-2-03", "2026-13-01", "2023-02-29", "20261216", "2026-12-16T00:00:00Z", " 2026-12-16", "2026-12-16\n"} {
		if ValidDate(bad) {
			t.Errorf("ValidDate(%q) = true", bad)
		}
	}
	if !ValidID("a") || !ValidID("recurring:") || !ValidID("x.y:_-9") || ValidID("") || ValidID("-x") || ValidID("constructor") || ValidID("__proto__") || ValidID("prototype") || ValidID("has space") || ValidID("ă") {
		t.Fatal("ValidID disagrees with the client id rule")
	}
	if !ValidRef("") || ValidRef("constructor") {
		t.Fatal("ValidRef disagrees with the client ref rule")
	}
}

func TestBusinessDayUsesVietnamClock(t *testing.T) {
	// 2026-12-16T17:30:00Z is already 2026-12-17 00:30 in Asia/Ho_Chi_Minh.
	got := BusinessDay(parseUTC(t, "2026-12-16T17:30:00Z"))
	if got != "2026-12-17" {
		t.Fatalf("BusinessDay = %q", got)
	}
	if got := BusinessDay(parseUTC(t, "2026-12-16T16:59:59Z")); got != "2026-12-16" {
		t.Fatalf("BusinessDay = %q", got)
	}
}

func TestSnapshotSerializationIsDeterministicAndStrict(t *testing.T) {
	st := seed()
	SortAccounts(st.Accounts)
	SortCategories(st.Categories)
	a, err := Marshal(snapshot(st))
	if err != nil {
		t.Fatal(err)
	}
	st2 := seed()
	SortAccounts(st2.Accounts)
	SortCategories(st2.Categories)
	b, err := Marshal(snapshot(st2))
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatalf("same revision serialized differently:\n%s\n%s", a, b)
	}
	got := string(a)
	for _, want := range []string{`"version":"v1"`, `"revision":3`, `"businessDay":"2026-12-16"`, `"rules":[]`, `"budgets":[]`, `"recurringErrors":[]`, `"balances":{"cash-1":1500000`, `"bank-1":40000000`, `"wallet-1":2000000}`, `"totals":{"income":20000000,"expense":600000}`, `"parentId":null`, `"archived":false`, `"note":""`} {
		if !strings.Contains(got, want) {
			t.Errorf("snapshot missing %s:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{`"accounts":null`, `"archived":false,"icon`, `archived:false`, `e+21`, `.0`, `"source"`} {
		if strings.Contains(got, unwanted) {
			t.Errorf("snapshot must not contain %q", unwanted)
		}
	}
}

func snapshot(st LedgerState) Snapshot {
	categories := st.Categories
	return Snapshot{Version: APIVersion, Revision: st.Revision, BusinessDay: st.BusinessDay, Accounts: st.Accounts,
		Categories: categories, Transactions: st.Transactions, Rules: []Rule{}, Budgets: []BudgetSeries{},
		RecurringErrors: []RecurringError{}, Balances: BalancesOf(st), Totals: TotalsOf(st)}
}
