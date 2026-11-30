package httpx

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

const (
	DefaultLimit = 50
	MaxLimit     = 200
)

// Page is a list response: {"items": [...], "next_cursor": "..." | null}.
type Page[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// Cursor marks the last item of a page. Lists are ordered by (At, ID)
// descending, so the next page starts strictly after it.
type Cursor struct {
	At time.Time `json:"t"`
	ID string    `json:"id"`
}

// Encode returns the opaque string form of the cursor.
func (c Cursor) Encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// PageParams are the parsed ?limit= and ?cursor= query parameters.
// Cursor is nil on the first page.
type PageParams struct {
	Limit  int
	Cursor *Cursor
}

// ParsePage reads ?limit= (default 50, max 200) and ?cursor=.
func ParsePage(r *http.Request) (PageParams, error) {
	p := PageParams{Limit: DefaultLimit}
	q := r.URL.Query()
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxLimit {
			return p, InvalidRequest("limit must be between 1 and %d", MaxLimit)
		}
		p.Limit = n
	}
	if v := q.Get("cursor"); v != "" {
		b, err := base64.RawURLEncoding.DecodeString(v)
		var c Cursor
		if err != nil || json.Unmarshal(b, &c) != nil || c.ID == "" || c.At.IsZero() {
			return p, InvalidRequest("cursor is invalid")
		}
		p.Cursor = &c
	}
	return p, nil
}

// NewPage builds a page from up to limit+1 fetched rows: fetching one extra
// row tells whether there is a next page without a separate count query.
func NewPage[T any](rows []T, limit int, cursorOf func(T) Cursor) Page[T] {
	if rows == nil {
		rows = []T{}
	}
	if len(rows) <= limit {
		return Page[T]{Items: rows}
	}
	rows = rows[:limit]
	next := cursorOf(rows[limit-1]).Encode()
	return Page[T]{Items: rows, NextCursor: &next}
}
