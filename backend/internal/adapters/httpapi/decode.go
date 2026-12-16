package httpapi

import (
	"encoding/json/v2"

	"github.com/duckdzung/moneko-app/backend/internal/ledger/domain"
)

// strictOptions mirror the client's strictObject: unknown members are rejected.
// encoding/json/v2 already rejects duplicate members, invalid UTF-8 and
// case-insensitive name matches by default, and accepts exactly one JSON value.
var strictOptions = json.RejectUnknownMembers(true)

// envelope reads only the discriminator. Other members are checked by the
// transaction-specific shape below or rejected as an unsupported command.
type envelope struct {
	Type *string `json:"type"`
}

type draftShape struct {
	Kind        *string `json:"kind"`
	Amount      *int64  `json:"amount"`
	Account     *string `json:"account"`
	Target      *string `json:"target"`
	Category    *string `json:"category"`
	Date        *string `json:"date"`
	Fee         *int64  `json:"fee"`
	FeeCategory *string `json:"feeCategory"`
	Note        *string `json:"note"`
}

// transactionShape matches {type:'transaction.save', id, originalId?, draft}.
// Every member is a pointer so that null and missing are distinguishable from
// a legitimate zero (fee: 0, note: "").
type transactionShape struct {
	Type       string      `json:"type"`
	ID         *string     `json:"id"`
	OriginalID *string     `json:"originalId"`
	Draft      *draftShape `json:"draft"`
}

type parsedCommand struct {
	Type       string
	ID         string
	OriginalID *string
	Draft      struct {
		Kind, Account, Target, Category, Date, FeeCategory, Note string
		Amount, Fee                                              int64
	}
}

// strictCommand decodes and validates one LedgerCommand body. A non-nil error is
// always reported to the client as 400 INVALID_BODY without touching the ledger.
func strictCommand(body []byte) (parsedCommand, error) {
	var out parsedCommand
	var env envelope
	// Unknown members are allowed here: commands this spike does not implement
	// keep their own shape and are rejected later as unsupported, not malformed.
	if err := json.Unmarshal(body, &env); err != nil || env.Type == nil || *env.Type == "" {
		return out, errInvalidBody
	}
	out.Type = *env.Type
	if *env.Type != "transaction.save" {
		return out, nil
	}

	var in transactionShape
	if err := json.Unmarshal(body, &in, strictOptions); err != nil {
		return out, errInvalidBody
	}
	d := in.Draft
	if in.ID == nil || d == nil || d.Kind == nil || d.Amount == nil || d.Account == nil || d.Target == nil ||
		d.Category == nil || d.Date == nil || d.Fee == nil || d.FeeCategory == nil || d.Note == nil {
		return out, errInvalidBody
	}
	// Client shape rules (zod): id/ref formats, positive integer amount, non-negative fee, real date.
	if !domain.ValidID(*in.ID) || (in.OriginalID != nil && !domain.ValidID(*in.OriginalID)) {
		return out, errInvalidBody
	}
	if *d.Amount <= 0 || *d.Amount > domain.MaxSafeInteger || *d.Fee < 0 || *d.Fee > domain.MaxSafeInteger {
		return out, errInvalidBody
	}
	if !domain.ValidID(*d.Account) || !domain.ValidRef(*d.Target) || !domain.ValidRef(*d.Category) ||
		!domain.ValidRef(*d.FeeCategory) || !domain.ValidDate(*d.Date) {
		return out, errInvalidBody
	}
	out.ID = *in.ID
	out.OriginalID = in.OriginalID
	out.Draft.Kind = *d.Kind
	out.Draft.Amount = *d.Amount
	out.Draft.Account = *d.Account
	out.Draft.Target = *d.Target
	out.Draft.Category = *d.Category
	out.Draft.Date = *d.Date
	out.Draft.Fee = *d.Fee
	out.Draft.FeeCategory = *d.FeeCategory
	out.Draft.Note = *d.Note
	return out, nil
}
