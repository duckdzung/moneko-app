package domain

import "strings"

// TransferCommand is the decoded transaction.save input for one transfer.
// All money fields are checked integer VND; nothing is coerced.
type TransferCommand struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Amount      int64  `json:"amount"`
	Account     string `json:"account"`
	Target      string `json:"target"`
	Category    string `json:"category"`
	Date        string `json:"date"`
	Fee         int64  `json:"fee"`
	FeeCategory string `json:"feeCategory"`
	Note        string `json:"note"`
}

const transferName = "Chuyển khoản"
const transferIcon = "ArrowLeftRight"

func findAccount(accounts []Account, id string) *Account {
	for i := range accounts {
		if accounts[i].ID == id {
			return &accounts[i]
		}
	}
	return nil
}

// CreateTransfer ports the mock rules for a new transfer (validateTransaction then
// validateLedgerUpdate), in the same order, against the ledger that owns the caller.
// An account or category from another ledger is simply absent here, so a foreign
// reference is rejected exactly like an unknown one and nothing is written.
func CreateTransfer(cmd TransferCommand, st LedgerState) (Transaction, *Error) {
	if cmd.Kind != string(KindTransfer) {
		return Transaction{}, NewError(CodeValidationFailed, MsgUnsupportedKind)
	}
	if strings.HasPrefix(cmd.ID, "recurring:") || hasTransaction(st.Transactions, cmd.ID) {
		return Transaction{}, NewError(CodeConflict, MsgDuplicateID)
	}
	if cmd.Amount <= 0 || cmd.Amount > MaxSafeInteger {
		return Transaction{}, NewError(CodeValidationFailed, MsgAmount)
	}
	if !ValidDate(cmd.Date) {
		return Transaction{}, NewError(CodeValidationFailed, MsgDate)
	}
	source := findAccount(st.Accounts, cmd.Account)
	if source == nil || !source.Active() {
		return Transaction{}, NewError(CodeValidationFailed, MsgSourceAccount)
	}
	target := findAccount(st.Accounts, cmd.Target)
	if target == nil || !target.Active() || target.ID == source.ID {
		return Transaction{}, NewError(CodeValidationFailed, MsgTargetAccount)
	}
	if cmd.Fee < 0 || cmd.Fee > MaxSafeInteger || cmd.Amount+cmd.Fee > MaxSafeInteger {
		return Transaction{}, NewError(CodeValidationFailed, MsgFee)
	}
	if cmd.Fee > 0 && !CanUseCategory(st.Categories, cmd.FeeCategory, "expense") {
		return Transaction{}, NewError(CodeValidationFailed, MsgFeeCategory)
	}

	row := Transaction{
		ID:        cmd.ID,
		Name:      transferName,
		Icon:      transferIcon,
		Kind:      KindTransfer,
		AccountID: cmd.Account,
		SourceID:  &cmd.Account,
		TargetID:  &cmd.Target,
		Amount:    cmd.Amount,
		Fee:       &cmd.Fee,
		Note:      cmd.Note,
		Date:      cmd.Date,
	}
	if cmd.Fee > 0 {
		row.FeeCategoryID = &cmd.FeeCategory
	}

	next := st
	next.Transactions = append(append([]Transaction(nil), st.Transactions...), row)
	if !SafeLedger(next) {
		return Transaction{}, NewError(CodeValidationFailed, MsgPrecision)
	}
	return row, nil
}

func hasTransaction(rows []Transaction, id string) bool {
	for _, t := range rows {
		if t.ID == id {
			return true
		}
	}
	return false
}
