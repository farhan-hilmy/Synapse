package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"synapse/internal/connection"
	"synapse/internal/email"
	"synapse/internal/platform/secrets"
	"synapse/internal/project"
)

// Options tune the worker pool. Zero values take the defaults.
type Options struct {
	Workers      int           // concurrent deliveries (default 4)
	PollInterval time.Duration // wait when there's nothing due (default 1 s)
	Lease        time.Duration // how long a claim is held (default 90 s: longer than the 60 s maximum timeout)
	BaseDelay    time.Duration // first retry delay (default 10 s)
	MaxDelay     time.Duration // retry delay cap (default 1 h)
	ReapInterval time.Duration // how often expired leases are reclaimed (default 15 s)
	ResendURL    string        // Resend's API (default email.ResendURL); tests point it elsewhere

	// PlatformEmailKey is the platform email account's Resend key, used by
	// email_out connections without a key of their own. "" = no account.
	PlatformEmailKey string
}

func (o *Options) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	if o.Workers <= 0 {
		o.Workers = 4
	}
	set(&o.PollInterval, time.Second)
	set(&o.Lease, 90*time.Second)
	set(&o.BaseDelay, 10*time.Second)
	set(&o.MaxDelay, time.Hour)
	set(&o.ReapInterval, 15*time.Second)
	if o.ResendURL == "" {
		o.ResendURL = email.ResendURL
	}
}

type connections interface {
	Get(ctx context.Context, projectID, id uuid.UUID) (connection.Connection, error)
}

// projects gives a project's current settings (its email permissions).
type projects interface {
	GetProject(ctx context.Context, id uuid.UUID) (project.Project, error)
}

// Pool sends due deliveries to their destinations.
type Pool struct {
	repo     *Repo
	conns    connections
	projects projects
	sealer   *secrets.Sealer
	client   *http.Client
	opts     Options
	log      *slog.Logger
}

func NewPool(repo *Repo, conns connections, projects projects, sealer *secrets.Sealer, client *http.Client, log *slog.Logger, opts Options) *Pool {
	opts.defaults()
	return &Pool{repo: repo, conns: conns, projects: projects, sealer: sealer, client: client, opts: opts, log: log}
}

// Run works until ctx is cancelled, then lets in-flight attempts finish.
func (p *Pool) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range p.opts.Workers {
		wg.Go(func() { p.work(ctx) })
	}
	wg.Go(func() { p.reap(ctx) })
	wg.Wait()
}

func (p *Pool) work(ctx context.Context) {
	for ctx.Err() == nil {
		j, err := p.repo.claim(ctx, p.opts.Lease)
		if err != nil && ctx.Err() == nil {
			p.log.Error("claim delivery", "error", err)
		}
		if j == nil {
			sleep(ctx, p.idleWait())
			continue
		}
		// The attempt and its bookkeeping finish even during shutdown, so a
		// sent request is always recorded; the lease covers a hard crash.
		p.attempt(context.WithoutCancel(ctx), j)
	}
}

// idleWait spreads idle workers out so they don't poll in lockstep.
func (p *Pool) idleWait() time.Duration {
	return p.opts.PollInterval/2 + rand.N(p.opts.PollInterval)
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (p *Pool) attempt(ctx context.Context, j *job) {
	res := p.send(ctx, j)
	err := p.repo.finish(ctx, j, res, Backoff(j.Attempts, p.opts.BaseDelay, p.opts.MaxDelay))
	switch {
	case errors.Is(err, ErrLostLease):
		p.log.Warn("delivery lease lost; result discarded", "delivery_id", j.ID, "attempt", j.Attempts)
	case err != nil:
		p.log.Error("record delivery attempt", "delivery_id", j.ID, "error", err)
	}
}

const excerptBytes = 2 << 10

// envelope is the body a destination receives (ARCHITECTURE.md §7, "Delivery envelope").
type envelope struct {
	ID         uuid.UUID       `json:"id"`
	Type       string          `json:"type"`
	Project    string          `json:"project"`
	ReceivedAt time.Time       `json:"received_at"`
	Payload    json.RawMessage `json:"payload"`
}

// failure is an attempt that ended in error after starting at start.
func failure(start time.Time, outcome Outcome, msg string) attemptResult {
	return attemptResult{StartedAt: start, Duration: time.Since(start), Outcome: outcome, Error: msg}
}

// send makes one attempt. It never returns an error: every failure becomes a
// recorded outcome.
func (p *Pool) send(ctx context.Context, j *job) attemptResult {
	start := time.Now()
	fail := func(outcome Outcome, msg string) attemptResult { return failure(start, outcome, msg) }

	if j.DestinationConnectionID == nil {
		return fail(OutcomePermanent, "destination connection was deleted")
	}
	conn, err := p.conns.Get(ctx, j.ProjectID, *j.DestinationConnectionID)
	if errors.Is(err, connection.ErrNotFound) {
		return fail(OutcomePermanent, "destination connection was deleted")
	}
	if err != nil {
		return fail(OutcomeRetryable, "load destination: "+err.Error())
	}
	if !conn.Enabled {
		return fail(OutcomeRetryable, "destination connection is disabled")
	}
	switch conn.Kind {
	case connection.KindHTTPOut:
		return p.sendHTTP(ctx, j, conn, start)
	case connection.KindEmailOut:
		return p.sendEmail(ctx, j, conn, start)
	}
	return fail(OutcomePermanent, fmt.Sprintf("destination is a %s connection, which can't receive deliveries", conn.Kind))
}

// sendHTTP POSTs the delivery envelope to an http_out destination.
func (p *Pool) sendHTTP(ctx context.Context, j *job, conn connection.Connection, start time.Time) attemptResult {
	fail := func(outcome Outcome, msg string) attemptResult { return failure(start, outcome, msg) }
	var cfg connection.HTTPOutConfig
	if err := json.Unmarshal(conn.Config, &cfg); err != nil {
		return fail(OutcomePermanent, "destination config is unreadable: "+err.Error())
	}
	var sec connection.HTTPOutSecret
	if _, err := connection.OpenSecret(p.sealer, conn, &sec); err != nil {
		return fail(OutcomePermanent, "destination secret can't be opened (was SYNAPSE_MASTER_KEY changed?)")
	}

	body, err := json.Marshal(envelope{ID: j.EventID, Type: j.EventType, Project: j.ProjectSlug, ReceivedAt: j.ReceivedAt, Payload: j.Payload})
	if err != nil {
		return fail(OutcomePermanent, "build request: "+err.Error())
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cfg.URL, bytes.NewReader(body))
	if err != nil {
		return fail(OutcomePermanent, "build request: "+err.Error())
	}
	for k, v := range sec.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Synapse")
	req.Header.Set("Synapse-Event-Id", j.EventID.String())
	req.Header.Set("Synapse-Delivery-Id", j.ID.String())
	req.Header.Set("Synapse-Attempt", strconv.Itoa(j.Attempts))
	if sec.SigningKey != "" {
		req.Header.Set("Synapse-Signature", Sign(sec.SigningKey, time.Now(), body))
	}

	resp, err := p.client.Do(req)
	if err != nil {
		res := fail(OutcomeRetryable, describe(0, err, timeout))
		if reqCtx.Err() != nil {
			res.Error = describe(0, context.DeadlineExceeded, timeout)
		}
		return res
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, excerptBytes))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20)) // drain a little so the connection can be reused

	status := resp.StatusCode
	res := attemptResult{
		StartedAt: start, Duration: time.Since(start), HTTPStatus: &status,
		Outcome: Classify(status, nil), Error: describe(status, nil, timeout),
	}
	if excerpt := cleanExcerpt(raw); excerpt != "" {
		res.Excerpt = &excerpt
	}
	return res
}

// cleanExcerpt makes a response snippet safe to store as Postgres text: valid
// UTF-8 (the 2 KiB cut can split a character) and no NUL bytes.
func cleanExcerpt(b []byte) string {
	return strings.ReplaceAll(strings.ToValidUTF8(string(b), "�"), "\x00", "")
}

// reap reclaims deliveries whose worker stopped mid-attempt. Each one is
// recorded as a failed attempt and retried, or marked dead if it was the last.
func (p *Pool) reap(ctx context.Context) {
	for ctx.Err() == nil {
		sleep(ctx, p.opts.ReapInterval)
		if ctx.Err() != nil {
			return
		}
		jobs, err := p.repo.expired(ctx, 100)
		if err != nil {
			p.log.Error("find expired deliveries", "error", err)
			continue
		}
		for _, j := range jobs {
			res := attemptResult{StartedAt: time.Now(), Outcome: OutcomeRetryable,
				Error: "the worker stopped before the attempt finished (lease expired)"}
			err := p.repo.finish(ctx, j, res, Backoff(j.Attempts, p.opts.BaseDelay, p.opts.MaxDelay))
			if err != nil && !errors.Is(err, ErrLostLease) {
				p.log.Error("reclaim delivery", "delivery_id", j.ID, "error", err)
			}
		}
	}
}
