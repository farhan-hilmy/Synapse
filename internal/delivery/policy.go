package delivery

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

type Outcome string

const (
	OutcomeSuccess   Outcome = "success"
	OutcomeRetryable Outcome = "retryable_error"
	OutcomePermanent Outcome = "permanent_error"
)

// Backoff is the wait before attempt n+1, after attempt n failed:
// min(base · 2^(n−1), max), with ±20 % jitter so retries don't arrive in waves.
// With the defaults (10 s, 1 h) the waits are about 10 s, 20 s, 40 s, 80 s, …
func Backoff(n int, base, max time.Duration) time.Duration {
	d := base
	for i := 1; i < n && d < max; i++ { // doubling with a cap can't overflow
		d *= 2
	}
	d = min(d, max)
	jitter := 0.8 + 0.4*rand.Float64()
	return time.Duration(float64(d) * jitter)
}

// Classify turns an HTTP result into an outcome.
//
//	2xx                                → success
//	408, 429, 5xx, network or timeout  → retryable: the destination may recover
//	other 1xx/3xx/4xx                  → permanent: retrying the same request won't help
func Classify(status int, err error) Outcome {
	if err != nil {
		return OutcomeRetryable
	}
	switch {
	case status >= 200 && status < 300:
		return OutcomeSuccess
	case status == http.StatusRequestTimeout, status == http.StatusTooManyRequests, status >= 500:
		return OutcomeRetryable
	default:
		return OutcomePermanent
	}
}

// describe renders an attempt's error for people reading the timeline.
func describe(status int, err error, timeout time.Duration) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("timeout after %s", timeout)
	case err != nil:
		return err.Error()
	case status < 200 || status >= 300:
		return fmt.Sprintf("HTTP %d %s", status, http.StatusText(status))
	}
	return ""
}

// Sign returns the Synapse-Signature header value:
// t=<unix seconds>,v1=<hex hmac_sha256(key, "<t>.<body>")>. Including the
// timestamp lets receivers reject replays of old requests.
func Sign(key string, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}
