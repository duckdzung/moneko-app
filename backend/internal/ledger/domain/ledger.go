// Package domain holds pure ledger rules and types: money, dates and operations.
// It imports no HTTP, ORM, telemetry SDK or I/O. Struct tags only describe the
// approved v1 wire shape (src/api/contracts.ts); callers supply time as input.
package domain

import (
	"time"
)

// MaxSafeInteger is the largest integer the web client represents exactly.
const MaxSafeInteger int64 = 1<<53 - 1

// APIVersion is the only snapshot version this spike serves.
const APIVersion = "v1"

// Location is the business clock zone. Asia/Ho_Chi_Minh has been UTC+7 without
// daylight saving for every date the ledger can hold, so a fixed zone is exact
// and does not depend on host tzdata.
var Location = time.FixedZone("Asia/Ho_Chi_Minh", 7*60*60)

// BusinessDay returns the YYYY-MM-DD business date of t.
func BusinessDay(t time.Time) string {
	return t.In(Location).Format("2006-01-02")
}

// Kind is a transaction kind as stored and sent on the wire.
type Kind string

const (
	KindIncome   Kind = "income"
	KindExpense  Kind = "expense"
	KindTransfer Kind = "transfer"
)

// Account is a ledger account in v1 AccountDto shape and order.
type Account struct {
	ID             string `json:"id"`
	Serial         int64  `json:"serial"`
	Label          string `json:"label"`
	Type           string `json:"type"`
	OpeningBalance int64  `json:"openingBalance"`
	Icon           string `json:"icon"`
	Tone           string `json:"tone"`
	Note           string `json:"note"`
	Archived       bool   `json:"archived,omitzero"`
}

// Active reports whether an account exists, is not archived and has an active state.
func (a Account) Active() bool { return a.ID != "" && !a.Archived }

// Category is the two-level category record in v1 CategoryDto shape and order.
type Category struct {
	ID       string  `json:"id"`
	Type     string  `json:"type"`
	ParentID *string `json:"parentId"`
	Value    string  `json:"value"`
	Icon     string  `json:"icon"`
	Tone     string  `json:"tone"`
	Order    int64   `json:"order"`
	Archived bool    `json:"archived"`
}

// Transaction is a ledger row in v1 TransactionDto shape and order.
// expense amount < 0; income and transfer amount > 0; transfer carries source, target and fee.
type Transaction struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Icon          string  `json:"icon"`
	Kind          Kind    `json:"kind"`
	AccountID     string  `json:"account"`
	SourceID      *string `json:"source,omitzero"`
	TargetID      *string `json:"target,omitzero"`
	CategoryID    *string `json:"categoryId,omitzero"`
	Amount        int64   `json:"amount"`
	Fee           *int64  `json:"fee,omitzero"`
	FeeCategoryID *string `json:"feeCategoryId,omitzero"`
	Note          string  `json:"note"`
	Date          string  `json:"date"`
}

// LedgerState is the canonical content of one ledger at one revision.
type LedgerState struct {
	Revision     int64
	BusinessDay  string
	Accounts     []Account
	Categories   []Category
	Transactions []Transaction
}

// Rule, BudgetSeries and RecurringError complete the v1 snapshot shape.
// The spike has no scheduler or budgets, so Rules and Budgets are always empty.
type Rule struct{}

type BudgetSeries struct{}

type RecurringError struct {
	ID      string `json:"id"`
	Message string `json:"message"`
}

// BalanceEntry is one account balance; Balances keeps account order on the wire.
type BalanceEntry struct {
	Key   string
	Value int64
}

type Totals struct {
	Income  int64 `json:"income"`
	Expense int64 `json:"expense"`
}

// Snapshot is the v1 LedgerSnapshot. Equal revisions always serialize equally,
// including BusinessDay, because the business day is stored with the ledger.
type Snapshot struct {
	Version         string           `json:"version"`
	Revision        int64            `json:"revision"`
	BusinessDay     string           `json:"businessDay"`
	Accounts        []Account        `json:"accounts"`
	Categories      []Category       `json:"categories"`
	Transactions    []Transaction    `json:"transactions"`
	Rules           []Rule           `json:"rules"`
	Budgets         []BudgetSeries   `json:"budgets"`
	RecurringErrors []RecurringError `json:"recurringErrors"`
	Balances        Balances         `json:"balances"`
	Totals          Totals           `json:"totals"`
}

// Balances marshals as a JSON object in account order (never null).
type Balances []BalanceEntry

// ApiError is the v1 error envelope with the client's status whitelist.
type ApiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// CommandResult is the v1 command envelope.
type CommandResult struct {
	OK    bool      `json:"ok"`
	Data  *Snapshot `json:"data,omitzero"`
	Error *ApiError `json:"error,omitzero"`
}

// Receipt is a persisted ledger-scoped command outcome.
type Receipt struct {
	CommandHash string
	Revision    int64
	Response    []byte
}
