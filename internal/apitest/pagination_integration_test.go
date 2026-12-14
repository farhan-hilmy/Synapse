//go:build integration

package apitest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// pagedApp lists items newest first, pageSize at a time, by cursor or page
// number. With window > 0 and no paging it shows only the newest window
// items, like a list with a fixed length.
type pagedApp struct {
	srv      *httptest.Server
	mu       sync.Mutex
	items    []string // oldest first; the list shows them newest first
	requests atomic.Int32
}

func newPagedApp(t *testing.T, pageSize, window int) *pagedApp {
	app := &pagedApp{}
	app.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		app.requests.Add(1)
		app.mu.Lock()
		newest := make([]string, len(app.items))
		for i, id := range app.items {
			newest[len(app.items)-1-i] = id
		}
		app.mu.Unlock()
		if window > 0 && len(newest) > window {
			newest = newest[:window]
		}

		q := r.URL.Query()
		start := 0
		switch {
		case q.Get("cursor") != "":
			start, _ = strconv.Atoi(q.Get("cursor"))
		case q.Get("page") != "":
			p, _ := strconv.Atoi(q.Get("page"))
			start = (p - 1) * pageSize
		}
		end := min(start+pageSize, len(newest))
		if pageSize == 0 || start > len(newest) {
			start, end = 0, len(newest)
		}
		out := map[string]any{"data": []map[string]any{}}
		var page []map[string]any
		for _, id := range newest[start:end] {
			page = append(page, map[string]any{"id": id, "state": "done"})
		}
		if page != nil {
			out["data"] = page
		}
		if pageSize > 0 && end < len(newest) {
			out["next"] = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(app.srv.Close)
	return app
}

func (app *pagedApp) add(n int) {
	app.mu.Lock()
	defer app.mu.Unlock()
	for range n {
		app.items = append(app.items, fmt.Sprintf("item-%03d", len(app.items)+1))
	}
}

var pagedConnections atomic.Int32

func (a *api) pagedConnection(key string, app *pagedApp, pagination string) string {
	n := pagedConnections.Add(1)
	return a.must(a.do("POST", "/v1/connections", key, `{"name":"paged-`+strconv.Itoa(int(n))+`","kind":"poll_http","config":{
		"list_url":"`+app.srv.URL+`/items","items_path":"data","id_path":"id",
		"ready":[{"path":"state","op":"eq","value":"done"}],"event_type":"app.item.done"`+pagination+`}}`), 201).str("id")
}

func TestPollCursorPagination(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	app := newPagedApp(t, 10, 0)
	app.add(25)
	conn := a.pagedConnection(key, app, `,"pagination":{"type":"cursor","cursor_path":"next"}`)

	r := a.pollNow(key, conn)
	if counts(r) != [3]int{25, 25, 25} || r.body["warning"] != nil || app.requests.Load() != 3 {
		t.Fatalf("first poll: %v after %d requests", r.body, app.requests.Load())
	}

	// Nothing new: the first page has no new items, so it stops there.
	app.requests.Store(0)
	if r := a.pollNow(key, conn); counts(r) != [3]int{10, 10, 0} || app.requests.Load() != 1 {
		t.Fatalf("second poll: %v after %d requests", r.body, app.requests.Load())
	}

	// 12 new: 10 on page 1, 2 on page 2 (with 8 known), and page 3, all known, ends the poll.
	app.add(12)
	app.requests.Store(0)
	if r := a.pollNow(key, conn); r.body["items_new"] != 12.0 || app.requests.Load() != 3 {
		t.Fatalf("third poll: %v after %d requests", r.body, app.requests.Load())
	}
}

func TestPollPagePaginationAndCap(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	app := newPagedApp(t, 10, 0)
	app.add(35)
	conn := a.pagedConnection(key, app, `,"pagination":{"type":"page","max_pages":2}`)

	// The cap stops it after 2 pages, while the last page was still all new.
	r := a.pollNow(key, conn)
	if counts(r) != [3]int{20, 20, 20} || app.requests.Load() != 2 {
		t.Fatalf("capped poll: %v after %d requests", r.body, app.requests.Load())
	}
	if w, _ := r.body["warning"].(string); w == "" || !strings.Contains(w, "max_pages (2)") {
		t.Fatalf("expected a max_pages warning: %v", r.body["warning"])
	}
	// Raising max_pages doesn't reach the older items: the first page is now
	// known, so the poll stops there. The warning is what tells people to act.
	a.must(a.do("PATCH", "/v1/connections/"+conn, key, `{"config":{"list_url":"`+app.srv.URL+`/items","items_path":"data","id_path":"id",
		"ready":[{"path":"state","op":"eq","value":"done"}],"event_type":"app.item.done","pagination":{"type":"page","max_pages":10}}}`), 200)
	r = a.pollNow(key, conn)
	if r.body["items_new"] != 0.0 {
		t.Fatalf("after raising max_pages, a known first page still stops the poll: %v", r.body)
	}

	// Health shows the warning without counting it as a failure.
	h := a.health(key, conn)
	if h.str("status") != "healthy" || h.body["last_warning"] == nil || h.body["polls"].(map[string]any)["warned"] != 1.0 {
		t.Fatalf("health: %v", h.body)
	}
}

func TestPollGapWarningWithoutPagination(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	app := newPagedApp(t, 0, 5) // a fixed-length list of the newest 5
	app.add(5)
	conn := a.pagedConnection(key, app, "")

	// First poll: everything is new, but there's no earlier poll to compare with.
	if r := a.pollNow(key, conn); counts(r) != [3]int{5, 5, 5} || r.body["warning"] != nil {
		t.Fatalf("first poll: %v", r.body)
	}
	// Three new items: some of the list is known, so nothing was missed.
	app.add(3)
	if r := a.pollNow(key, conn); r.body["items_new"] != 3.0 || r.body["warning"] != nil {
		t.Fatalf("second poll: %v", r.body)
	}
	// Seven new items, but the list only shows 5: every one is new, so some were missed.
	app.add(7)
	r := a.pollNow(key, conn)
	w, _ := r.body["warning"].(string)
	if r.body["items_new"] != 5.0 || !strings.Contains(w, "some may have been missed") {
		t.Fatalf("third poll: %v", r.body)
	}
	if h := a.health(key, conn); h.str("status") != "healthy" || h.body["last_warning"] == nil {
		t.Fatalf("health: %v", h.body)
	}
}
