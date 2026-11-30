package delivery

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestBackoff(t *testing.T) {
	base, max := 10*time.Second, time.Hour
	cases := []struct {
		n    int
		want time.Duration
	}{
		{1, 10 * time.Second}, {2, 20 * time.Second}, {3, 40 * time.Second}, {4, 80 * time.Second},
		{9, 2560 * time.Second}, {10, time.Hour}, {64, time.Hour}, {0, 10 * time.Second},
	}
	for _, tc := range cases {
		for range 50 {
			got := Backoff(tc.n, base, max)
			lo, hi := time.Duration(float64(tc.want)*0.8), time.Duration(float64(tc.want)*1.2)
			if got < lo || got > hi {
				t.Fatalf("Backoff(%d) = %s, want within ±20%% of %s", tc.n, got, tc.want)
			}
		}
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		status int
		err    error
		want   Outcome
	}{
		{200, nil, OutcomeSuccess}, {204, nil, OutcomeSuccess},
		{408, nil, OutcomeRetryable}, {429, nil, OutcomeRetryable}, {500, nil, OutcomeRetryable}, {503, nil, OutcomeRetryable},
		{0, errors.New("connection refused"), OutcomeRetryable},
		{301, nil, OutcomePermanent}, {400, nil, OutcomePermanent}, {401, nil, OutcomePermanent},
		{404, nil, OutcomePermanent}, {422, nil, OutcomePermanent},
	}
	for _, tc := range cases {
		if got := Classify(tc.status, tc.err); got != tc.want {
			t.Errorf("Classify(%d, %v) = %s, want %s", tc.status, tc.err, got, tc.want)
		}
	}
}

func TestDescribe(t *testing.T) {
	if got := describe(503, nil, 0); got != "HTTP 503 Service Unavailable" {
		t.Errorf("got %q", got)
	}
	if got := describe(0, fmt.Errorf("post: %w", context.DeadlineExceeded), 10*time.Second); got != "timeout after 10s" {
		t.Errorf("got %q", got)
	}
	if got := describe(200, nil, 0); got != "" {
		t.Errorf("success described as %q", got)
	}
}

func TestSign(t *testing.T) {
	ts := time.Unix(1764480000, 0)
	body := []byte(`{"id":"x"}`)
	got := Sign("signing-key", ts, body)

	mac := hmac.New(sha256.New, []byte("signing-key"))
	mac.Write([]byte("1764480000." + string(body)))
	want := "t=1764480000,v1=" + hex.EncodeToString(mac.Sum(nil))
	if got != want {
		t.Fatalf("Sign = %s, want %s", got, want)
	}
	if strings.Contains(Sign("other-key", ts, body), want[len("t=1764480000,v1="):]) {
		t.Fatal("different keys gave the same signature")
	}
}
