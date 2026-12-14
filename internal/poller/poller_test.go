package poller

import (
	"encoding/json"
	"testing"

	"synapse/internal/connection"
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

func TestGapLikely(t *testing.T) {
	n := func(v int) *int { return &v }
	cases := []struct {
		name                  string
		prev                  *int
		seen, ready, newItems int
		want                  bool
	}{
		{"first poll ever", nil, 50, 50, 50, false},
		{"same length, all new", n(50), 50, 50, 50, true},
		{"same length, some known", n(50), 50, 50, 49, false},
		{"list grew: it isn't a fixed window", n(40), 50, 50, 50, false},
		{"nothing ready", n(50), 50, 0, 0, false},
		{"previous poll saw nothing", n(0), 0, 0, 0, false},
	}
	for _, tc := range cases {
		if got := gapLikely(tc.prev, tc.seen, tc.ready, tc.newItems); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNextPageURL(t *testing.T) {
	cursor := &connection.Pagination{Type: connection.PaginationCursor, Param: "after", CursorPath: "meta.next", MaxPages: 10}
	got, ok := nextPageURL("http://h/runs?limit=10", cursor, decode(t, `{"meta":{"next":"abc"}}`), 1)
	if !ok || got != "http://h/runs?after=abc&limit=10" {
		t.Errorf("cursor: %q %v", got, ok)
	}
	got, ok = nextPageURL("http://h/runs", cursor, decode(t, `{"meta":{"next":42}}`), 1)
	if !ok || got != "http://h/runs?after=42" {
		t.Errorf("numeric cursor: %q %v", got, ok)
	}
	for _, doc := range []string{`{"meta":{}}`, `{"meta":{"next":null}}`, `{"meta":{"next":""}}`} {
		if _, ok := nextPageURL("http://h/runs", cursor, decode(t, doc), 1); ok {
			t.Errorf("%s: expected no next page", doc)
		}
	}

	page := &connection.Pagination{Type: connection.PaginationPage, Param: "page", Start: 1, MaxPages: 10}
	if got, _ := nextPageURL("http://h/runs?page=1", page, nil, 1); got != "http://h/runs?page=2" {
		t.Errorf("page 2: %q", got)
	}
	zero := &connection.Pagination{Type: connection.PaginationPage, Param: "p", Start: 0, MaxPages: 10}
	if got, _ := nextPageURL("http://h/runs", zero, nil, 3); got != "http://h/runs?p=3" {
		t.Errorf("zero-based page 4: %q", got)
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
