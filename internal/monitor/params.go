// Package monitor answers "what happened?": the event list and timeline,
// connection health, and the summary report (ARCHITECTURE.md §8.4). It only
// reads; every number comes from rows the other modules already write.
package monitor

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"synapse/internal/platform/httpx"
)

const (
	minWindow     = 5 * time.Minute
	maxWindow     = 7 * 24 * time.Hour
	defaultWindow = time.Hour
	maxRange      = 90 * 24 * time.Hour
)

// parseWindow reads ?window= as a Go duration ("15m", "1h") or whole days
// ("7d"), and returns it with its label.
func parseWindow(r *http.Request) (time.Duration, string, error) {
	v := r.URL.Query().Get("window")
	if v == "" {
		return defaultWindow, "1h", nil
	}
	var d time.Duration
	var err error
	if days, ok := strings.CutSuffix(v, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		d = time.Duration(n) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(v)
	}
	if err != nil || d < minWindow || d > maxWindow {
		return 0, "", httpx.InvalidRequest("window must be between 5m and 7d, e.g. 15m, 1h or 7d")
	}
	return d, v, nil
}

// parseRange reads ?from= and ?to= (RFC 3339). Missing values default to the
// last 24 hours ending now.
func parseRange(r *http.Request) (from, to time.Time, err error) {
	q := r.URL.Query()
	to = time.Now().UTC()
	if v := q.Get("to"); v != "" {
		if to, err = time.Parse(time.RFC3339, v); err != nil {
			return from, to, httpx.InvalidRequest("to must be an RFC 3339 time, e.g. 2026-11-30T00:00:00Z")
		}
	}
	from = to.Add(-24 * time.Hour)
	if v := q.Get("from"); v != "" {
		if from, err = time.Parse(time.RFC3339, v); err != nil {
			return from, to, httpx.InvalidRequest("from must be an RFC 3339 time, e.g. 2026-11-30T00:00:00Z")
		}
	}
	if !from.Before(to) {
		return from, to, httpx.InvalidRequest("from must be before to")
	}
	if to.Sub(from) > maxRange {
		return from, to, httpx.InvalidRequest("the range can be at most 90 days")
	}
	return from.UTC(), to.UTC(), nil
}

// optionalTime reads an optional RFC 3339 query parameter.
func optionalTime(r *http.Request, name string) (*time.Time, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil, httpx.InvalidRequest("%s must be an RFC 3339 time, e.g. 2026-11-30T00:00:00Z", name)
	}
	return &t, nil
}
