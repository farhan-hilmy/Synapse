package httpx

import (
	"bytes"
	"encoding/json"
)

// Optional is a PATCH field that tells "absent" from "null" from a value:
//
//	{}             → Set=false            (leave unchanged)
//	{"f": null}    → Set=true, Null=true  (clear)
//	{"f": "x"}     → Set=true, Value="x"  (replace)
type Optional[T any] struct {
	Set   bool
	Null  bool
	Value T
}

func (o *Optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		o.Null = true
		return nil
	}
	return json.Unmarshal(b, &o.Value)
}
