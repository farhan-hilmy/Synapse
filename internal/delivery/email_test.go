package delivery

import (
	"testing"

	"synapse/internal/email"
)

func TestClassifyResend(t *testing.T) {
	cases := []struct {
		res  email.Result
		want Outcome
	}{
		{email.Result{Status: 200}, OutcomeSuccess},
		{email.Result{Status: 429, ErrName: "rate_limit_exceeded"}, OutcomeRetryable},
		{email.Result{Status: 429, ErrName: "daily_quota_exceeded"}, OutcomeRetryable},
		{email.Result{Status: 500}, OutcomeRetryable},
		{email.Result{Status: 503}, OutcomeRetryable},
		{email.Result{Status: 409, ErrName: "concurrent_idempotent_requests"}, OutcomeRetryable},
		{email.Result{Status: 409, ErrName: "invalid_idempotent_request"}, OutcomePermanent},
		{email.Result{Status: 403, ErrName: "validation_error"}, OutcomePermanent},
		{email.Result{Status: 401}, OutcomePermanent},
		{email.Result{Status: 422}, OutcomePermanent},
	}
	for _, tc := range cases {
		if got := classifyResend(tc.res); got != tc.want {
			t.Errorf("%d %s: %s, want %s", tc.res.Status, tc.res.ErrName, got, tc.want)
		}
	}
}
