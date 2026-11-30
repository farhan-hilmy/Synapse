package poller

import (
	"encoding/json"
	"testing"
)

func decode(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestItemsAt(t *testing.T) {
	if items, err := itemsAt(decode(t, `[{"id":1},{"id":2}]`), ""); err != nil || len(items) != 2 {
		t.Fatalf("root array: %v %v", items, err)
	}
	if items, err := itemsAt(decode(t, `{"data":{"items":[{"id":1}]}}`), "data.items"); err != nil || len(items) != 1 {
		t.Fatalf("nested array: %v %v", items, err)
	}
	for _, tc := range []struct{ doc, path, want string }{
		{`{"items":[]}`, "", "the list response is not an array; set items_path"},
		{`{"items":[]}`, "data", `items_path "data" is not in the list response`},
		{`{"items":{"a":1}}`, "items", `items_path "items" is not an array`},
	} {
		if _, err := itemsAt(decode(t, tc.doc), tc.path); err == nil || err.Error() != tc.want {
			t.Errorf("%s @ %q: err = %v, want %q", tc.doc, tc.path, err, tc.want)
		}
	}
}

func TestItemID(t *testing.T) {
	cases := []struct {
		item, path, want string
		ok               bool
	}{
		{`{"id":"run_1"}`, "id", "run_1", true},
		{`{"id":42}`, "id", "42", true},
		{`{"id":12345678901}`, "id", "12345678901", true},
		{`{"meta":{"id":"x"}}`, "meta.id", "x", true},
		{`{"id":""}`, "id", "", false},
		{`{"id":null}`, "id", "", false},
		{`{"id":{"a":1}}`, "id", "", false},
		{`{}`, "id", "", false},
	}
	for _, tc := range cases {
		got, ok := itemID(decode(t, tc.item), tc.path)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s @ %s: got %q %v, want %q %v", tc.item, tc.path, got, ok, tc.want, tc.ok)
		}
	}
}
