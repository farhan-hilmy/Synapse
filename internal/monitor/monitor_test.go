package monitor

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestHealthStatus(t *testing.T) {
	cases := []struct {
		name             string
		recent           []bool
		inWindow, failed int
		want             string
	}{
		{"no activity", nil, 0, 0, "unknown"},
		{"all good", []bool{false, false, false}, 10, 0, "healthy"},
		{"one failure in window", []bool{false, true, false}, 10, 1, "degraded"},
		{"three failures in a row", []bool{true, true, true}, 3, 3, "down"},
		{"down even if old activity is quiet", []bool{true, true, true}, 0, 0, "down"},
		{"two failures in a row only", []bool{true, true}, 2, 2, "degraded"},
		{"recovered", []bool{false, true, true}, 3, 2, "degraded"},
		{"old failure outside window", []bool{false, false, true}, 2, 0, "healthy"},
	}
	for _, tc := range cases {
		if got := healthStatus(tc.recent, tc.inWindow, tc.failed); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestParseWindow(t *testing.T) {
	ok := map[string]time.Duration{"": time.Hour, "5m": 5 * time.Minute, "90m": 90 * time.Minute, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}
	for in, want := range ok {
		d, label, err := parseWindow(httptest.NewRequest("GET", "/?window="+in, nil))
		if err != nil || d != want || label == "" {
			t.Errorf("%q: got %s %q %v", in, d, label, err)
		}
	}
	for _, in := range []string{"1m", "8d", "abc", "-1h", "1.5d"} {
		if _, _, err := parseWindow(httptest.NewRequest("GET", "/?window="+in, nil)); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestParseRange(t *testing.T) {
	from, to, err := parseRange(httptest.NewRequest("GET", "/", nil))
	if err != nil || to.Sub(from) != 24*time.Hour {
		t.Fatalf("default range: %s..%s %v", from, to, err)
	}
	from, to, err = parseRange(httptest.NewRequest("GET", "/?from=2026-11-01T00:00:00Z&to=2026-11-02T00:00:00Z", nil))
	if err != nil || from.Day() != 1 || to.Day() != 2 {
		t.Fatalf("explicit range: %s..%s %v", from, to, err)
	}
	for _, q := range []string{
		"from=yesterday",
		"from=2026-11-02T00:00:00Z&to=2026-11-01T00:00:00Z",
		"from=2026-01-01T00:00:00Z&to=2026-11-01T00:00:00Z",
	} {
		if _, _, err := parseRange(httptest.NewRequest("GET", "/?"+q, nil)); err == nil {
			t.Errorf("%s accepted", q)
		}
	}
}
