package delivery

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"synapse/internal/connection"
	"synapse/internal/email"
)

// sendEmail sends an email.send event through an email_out destination.
//
// The delivery's ID is the provider's idempotency key, so a retry after an
// unclear failure (a timeout, a dropped connection) never sends a second
// email. Problems with the event itself are permanent: retrying can't fix them.
//
// The project's email settings are read at each attempt, so an admin's change
// (platform email switched off, a sender removed) applies at once.
func (p *Pool) sendEmail(ctx context.Context, j *job, conn connection.Connection, start time.Time) attemptResult {
	fail := func(outcome Outcome, msg string) attemptResult { return failure(start, outcome, msg) }

	if j.EventType != email.EventType {
		return fail(OutcomePermanent, "an email_out destination only sends "+email.EventType+" events, not "+j.EventType)
	}
	var cfg connection.EmailOutConfig
	if err := json.Unmarshal(conn.Config, &cfg); err != nil {
		return fail(OutcomePermanent, "destination config is unreadable: "+err.Error())
	}
	var sec connection.EmailOutSecret
	ok, err := connection.OpenSecret(p.sealer, conn, &sec)
	if err != nil {
		return fail(OutcomePermanent, "destination secret can't be opened (was SYNAPSE_MASTER_KEY changed?)")
	}
	proj, err := p.projects.GetProject(ctx, j.ProjectID)
	if err != nil {
		return fail(OutcomeRetryable, "load project: "+err.Error())
	}

	// The connection's own key, or else the platform account's.
	apiKey := sec.APIKey
	if !ok || apiKey == "" {
		if problem := proj.PlatformEmailProblem(p.opts.PlatformEmailKey != ""); problem != "" {
			return fail(OutcomePermanent, "the email_out connection has no API key, and "+problem)
		}
		apiKey = p.opts.PlatformEmailKey
	}

	msg, err := email.Parse(j.Payload,
		email.Defaults{From: cfg.From, ReplyTo: cfg.ReplyTo},
		email.Rules{AllowedRecipientDomains: cfg.AllowedRecipientDomains, AllowedSenders: proj.AllowedSenders})
	if err != nil {
		return fail(OutcomePermanent, "the email can't be sent: payload."+err.Error())
	}

	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	provider := email.Resend{Client: p.client, BaseURL: p.opts.ResendURL, APIKey: apiKey}
	res, err := provider.Send(reqCtx, j.ID.String(), j.ProjectSlug, msg)
	if err != nil {
		if reqCtx.Err() != nil {
			err = context.DeadlineExceeded
		}
		return fail(OutcomeRetryable, describe(0, err, timeout))
	}

	status := res.Status
	out := attemptResult{StartedAt: start, Duration: time.Since(start), HTTPStatus: &status, Outcome: classifyResend(res)}
	if out.Outcome != OutcomeSuccess {
		out.Error = res.Describe()
	}
	if excerpt := cleanExcerpt(res.Body); excerpt != "" {
		out.Excerpt = &excerpt
	}
	return out
}

// classifyResend is Classify with Resend's idempotency conflicts sorted out:
// "another request with this key is in progress" is worth retrying; "this key
// was used for a different email" is not.
func classifyResend(res email.Result) Outcome {
	if res.Status == http.StatusConflict {
		if res.ErrName == "concurrent_idempotent_requests" {
			return OutcomeRetryable
		}
		return OutcomePermanent
	}
	return Classify(res.Status, nil)
}
