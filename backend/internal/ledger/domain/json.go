package domain

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
)

// Marshal serializes deterministically: struct fields in declared order and
// balances in account order. It never emits floating-point money.
func Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

// MarshalJSONTo writes the balances object without going through a Go map,
// whose iteration order is not deterministic.
func (b Balances) MarshalJSONTo(enc *jsontext.Encoder) error {
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	for _, e := range b {
		if err := enc.WriteToken(jsontext.String(e.Key)); err != nil {
			return err
		}
		if err := enc.WriteValue(strconv.AppendInt(nil, e.Value, 10)); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}
