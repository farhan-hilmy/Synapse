package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) Error {
	t.Helper()
	var body struct{ Error Error }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not the error format: %v: %s", err, rec.Body)
	}
	return body.Error
}

func TestHandleWritesAPIError(t *testing.T) {
	h := Handle(func(w http.ResponseWriter, r *http.Request) error {
		return ValidationFailed("config.list_url", "config.list_url is required")
	})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest("POST", "/", nil))

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d", rec.Code)
	}
	e := decodeError(t, rec)
	if e.Code != "validation_failed" || e.Message != "config.list_url is required" || e.Details["field"] != "config.list_url" {
		t.Fatalf("unexpected error body: %+v", e)
	}
}

func TestHandleHidesUnexpectedErrors(t *testing.T) {
	h := Handle(func(w http.ResponseWriter, r *http.Request) error {
		return errors.New("pq: password=hunter2 rejected")
	})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest("GET", "/", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "hunter2") {
		t.Fatal("internal error details leaked to the client")
	}
	if e := decodeError(t, rec); e.Code != "internal_error" {
		t.Fatalf("code = %q", e.Code)
	}
}

func TestDecodeJSON(t *testing.T) {
	type req struct {
		Name string `json:"name"`
	}
	cases := []struct {
		name, body string
		max        int64
		wantStatus int // 0 = success
	}{
		{"ok", `{"name":"a"}`, 100, 0},
		{"empty", ``, 100, http.StatusBadRequest},
		{"malformed", `{"name":`, 100, http.StatusBadRequest},
		{"unknown field", `{"nme":"a"}`, 100, http.StatusBadRequest},
		{"trailing value", `{"name":"a"}{}`, 100, http.StatusBadRequest},
		{"too large", `{"name":"` + strings.Repeat("x", 200) + `"}`, 100, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dst req
			r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
			err := DecodeJSON(httptest.NewRecorder(), r, &dst, tc.max)
			if tc.wantStatus == 0 {
				if err != nil || dst.Name != "a" {
					t.Fatalf("err = %v, dst = %+v", err, dst)
				}
				return
			}
			var e *Error
			if !errors.As(err, &e) || e.Status != tc.wantStatus {
				t.Fatalf("err = %v, want status %d", err, tc.wantStatus)
			}
		})
	}
}

func TestParsePage(t *testing.T) {
	c := Cursor{At: time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC), ID: "0193"}
	cases := []struct {
		query      string
		wantLimit  int
		wantCursor bool
		wantErr    bool
	}{
		{"", DefaultLimit, false, false},
		{"limit=10", 10, false, false},
		{"limit=200", 200, false, false},
		{"limit=0", 0, false, true},
		{"limit=201", 0, false, true},
		{"limit=abc", 0, false, true},
		{"cursor=" + c.Encode(), DefaultLimit, true, false},
		{"cursor=not-base64!", 0, false, true},
		{"cursor=e30", 0, false, true}, // "{}": decodes but is empty
	}
	for _, tc := range cases {
		p, err := ParsePage(httptest.NewRequest("GET", "/?"+tc.query, nil))
		if tc.wantErr {
			if err == nil {
				t.Errorf("%q: expected an error", tc.query)
			}
			continue
		}
		if err != nil || p.Limit != tc.wantLimit || (p.Cursor != nil) != tc.wantCursor {
			t.Errorf("%q: got %+v, %v", tc.query, p, err)
		}
		if tc.wantCursor && (!p.Cursor.At.Equal(c.At) || p.Cursor.ID != c.ID) {
			t.Errorf("%q: cursor did not round-trip: %+v", tc.query, p.Cursor)
		}
	}
}

func TestNewPage(t *testing.T) {
	cursorOf := func(n int) Cursor { return Cursor{At: time.Unix(int64(n), 0), ID: "id"} }

	p := NewPage([]int{1, 2}, 2, cursorOf)
	if len(p.Items) != 2 || p.NextCursor != nil {
		t.Fatalf("exact page: %+v", p)
	}
	p = NewPage([]int{1, 2, 3}, 2, cursorOf)
	if len(p.Items) != 2 || p.NextCursor == nil {
		t.Fatalf("page with more: %+v", p)
	}
	if got, _ := json.Marshal(NewPage([]int(nil), 2, cursorOf)); string(got) != `{"items":[],"next_cursor":null}` {
		t.Fatalf("empty page JSON = %s", got)
	}
}
