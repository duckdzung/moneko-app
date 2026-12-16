package domain

import (
	"sort"
)

// RowAccountEffect is the signed effect of one row on one account.
func RowAccountEffect(t Transaction, accountID string) int64 {
	if t.Kind == KindTransfer {
		effect := int64(0)
		if t.SourceID != nil && *t.SourceID == accountID {
			effect -= abs(t.Amount) + feeOf(t)
		}
		if t.TargetID != nil && *t.TargetID == accountID {
			effect += abs(t.Amount)
		}
		return effect
	}
	if t.AccountID == accountID {
		return t.Amount
	}
	return 0
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func feeOf(t Transaction) int64 {
	if t.Fee == nil {
		return 0
	}
	return *t.Fee
}

// BalancesOf derives balances from opening balances and rows; nothing is cached.
func BalancesOf(st LedgerState) Balances {
	out := make(Balances, 0, len(st.Accounts))
	for _, a := range st.Accounts {
		sum := a.OpeningBalance
		for _, t := range st.Transactions {
			sum += RowAccountEffect(t, a.ID)
		}
		out = append(out, BalanceEntry{Key: a.ID, Value: sum})
	}
	return out
}

// Totals sums income, expenses and transfer fees.
func TotalsOf(st LedgerState) Totals {
	var out Totals
	for _, t := range st.Transactions {
		switch t.Kind {
		case KindIncome:
			out.Income += t.Amount
		case KindExpense:
			out.Expense += abs(t.Amount)
		case KindTransfer:
			out.Expense += feeOf(t)
		}
	}
	return out
}

// SafeLedger is the approved conservative bound: the sum of absolute opening
// balances, row amounts (twice for transfers) and fees must stay exact for the client.
func SafeLedger(st LedgerState) bool {
	remaining := MaxSafeInteger
	consume := func(v int64) bool {
		n := abs(v)
		if n > remaining {
			return false
		}
		remaining -= n
		return true
	}
	for _, a := range st.Accounts {
		if !consume(a.OpeningBalance) {
			return false
		}
	}
	for _, t := range st.Transactions {
		if !consume(t.Amount) {
			return false
		}
		if t.Kind == KindTransfer && (!consume(t.Amount) || !consume(feeOf(t))) {
			return false
		}
	}
	return true
}

// SortAccounts orders accounts by serial then id (deterministic wire order).
func SortAccounts(accounts []Account) {
	sort.SliceStable(accounts, func(i, j int) bool {
		if accounts[i].Serial != accounts[j].Serial {
			return accounts[i].Serial < accounts[j].Serial
		}
		return accounts[i].ID < accounts[j].ID
	})
}

// SortCategories reproduces the fixture order: expense groups before income
// groups, each group by its root order, a parent before its children, children by order, then id.
func SortCategories(categories []Category) {
	rootOrder := func(c Category) int64 {
		if c.ParentID == nil {
			return c.Order
		}
		for _, p := range categories {
			if p.ID == *c.ParentID {
				return p.Order
			}
		}
		return c.Order
	}
	sort.SliceStable(categories, func(i, j int) bool {
		a, b := categories[i], categories[j]
		if a.Type != b.Type {
			return a.Type == "expense"
		}
		if ga, gb := rootOrder(a), rootOrder(b); ga != gb {
			return ga < gb
		}
		if (a.ParentID == nil) != (b.ParentID == nil) {
			return a.ParentID == nil
		}
		if a.Order != b.Order {
			return a.Order < b.Order
		}
		return a.ID < b.ID
	})
}

// categoryActive mirrors isCategoryActive: not archived, and a child needs an
// active root parent of the same type.
func categoryActive(categories []Category, id string) bool {
	var c *Category
	for i := range categories {
		if categories[i].ID == id {
			c = &categories[i]
		}
	}
	if c == nil || c.Archived {
		return false
	}
	if c.ParentID == nil {
		return true
	}
	for i := range categories {
		p := &categories[i]
		if p.ID == *c.ParentID {
			return p.ParentID == nil && p.Type == c.Type && !p.Archived
		}
	}
	return false
}

// CanUseCategory reports whether id is a category of the given type and is active.
func CanUseCategory(categories []Category, id, categoryType string) bool {
	found := false
	for _, c := range categories {
		if c.ID == id && c.Type == categoryType {
			found = true
		}
	}
	return found && categoryActive(categories, id)
}
