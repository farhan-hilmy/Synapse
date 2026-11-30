package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"synapse/internal/connection"
	"synapse/internal/filter"
	"synapse/internal/ingest"
	"synapse/internal/platform/secrets"
)

// maxResponseBytes bounds a list or detail response.
const maxResponseBytes = 10 << 20

type ingester interface {
	Ingest(ctx context.Context, in ingest.Input) (ingest.Result, error)
}

// Options tune the scheduler. Zero values take the defaults.
type Options struct {
	Tick  time.Duration // how often to look for due connections (default 1 s)
	Lease time.Duration // how long a poll may hold its connection (default 5 min)
}

// Poller polls poll_http connections.
type Poller struct {
	repo     *Repo
	ingester ingester
	sealer   *secrets.Sealer
	client   *http.Client
	log      *slog.Logger
	opts     Options
}

func New(repo *Repo, ing ingester, sealer *secrets.Sealer, client *http.Client, log *slog.Logger, opts Options) *Poller {
	if opts.Tick <= 0 {
		opts.Tick = time.Second
	}
	if opts.Lease <= 0 {
		opts.Lease = 5 * time.Minute
	}
	return &Poller{repo: repo, ingester: ing, sealer: sealer, client: client, log: log, opts: opts}
}

// Run polls due connections until ctx is cancelled. Polls of different
// connections run in parallel; a poll in progress finishes on shutdown.
func (p *Poller) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	t := time.NewTicker(p.opts.Tick)
	defer t.Stop()
	for {
		// Start every connection that is due now, then wait for the next tick.
		for ctx.Err() == nil {
			c, err := p.repo.claimDue(ctx, p.opts.Lease)
			if err != nil {
				if ctx.Err() == nil {
					p.log.Error("claim poll", "error", err)
				}
				break
			}
			if c == nil {
				break
			}
			wg.Go(func() { p.pollAndRecord(context.WithoutCancel(ctx), c, "schedule") })
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// PollNow polls one claimed connection immediately (POST /v1/connections/{id}/poll).
// The poll finishes and is recorded even if the caller disconnects.
func (p *Poller) PollNow(ctx context.Context, c *connection.Connection) (Run, error) {
	return p.pollAndRecord(context.WithoutCancel(ctx), c, "manual")
}

func (p *Poller) pollAndRecord(ctx context.Context, c *connection.Connection, trigger string) (Run, error) {
	defer func() {
		if err := p.repo.release(context.WithoutCancel(ctx), c.ID); err != nil {
			p.log.Error("release poll lease", "connection_id", c.ID, "error", err)
		}
	}()
	run := p.poll(ctx, c)
	run.Trigger = trigger
	run, err := p.repo.record(ctx, c, run)
	if err != nil {
		p.log.Error("record poll", "connection_id", c.ID, "error", err)
	}
	if run.Error != nil {
		p.log.Warn("poll had errors", "connection_id", c.ID, "error", *run.Error)
	}
	return run, err
}

// poll runs one cycle and reports what happened. It never fails as a whole:
// problems become the run's error, and items that failed are tried again on
// the next poll because they were not ingested.
func (p *Poller) poll(ctx context.Context, c *connection.Connection) (run Run) {
	start := time.Now()
	run = Run{ConnectionID: c.ID, StartedAt: start.UTC()}
	var problems []string
	// run is a named result, so this deferred summary is part of what's returned.
	defer func() {
		run.DurationMS = time.Since(start).Milliseconds()
		if len(problems) > 0 {
			msg := problems[0]
			if len(problems) > 1 {
				msg += fmt.Sprintf(" (and %d more)", len(problems)-1)
			}
			run.Error = &msg
		}
	}()

	var cfg connection.PollHTTPConfig
	if err := json.Unmarshal(c.Config, &cfg); err != nil {
		problems = append(problems, "config is unreadable: "+err.Error())
		return run
	}
	var sec connection.PollHTTPSecret
	if _, err := connection.OpenSecret(p.sealer, *c, &sec); err != nil {
		problems = append(problems, "secret can't be opened (was SYNAPSE_MASTER_KEY changed?)")
		return run
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second

	var list any
	if err := p.getJSON(ctx, cfg.ListURL, sec.Headers, timeout, &list); err != nil {
		problems = append(problems, "list: "+err.Error())
		return run
	}
	items, err := itemsAt(list, cfg.ItemsPath)
	if err != nil {
		problems = append(problems, err.Error())
		return run
	}
	run.ItemsSeen = len(items)

	// Keep ready items that have an id.
	type readyItem struct {
		id   string
		item any
	}
	var ready []readyItem
	for i, item := range items {
		if !cfg.Ready.Match(item) {
			continue
		}
		id, ok := itemID(item, cfg.IDPath)
		if !ok {
			problems = append(problems, fmt.Sprintf("item %d has no string or number at id_path %q", i, cfg.IDPath))
			continue
		}
		ready = append(ready, readyItem{id: id, item: item})
	}
	run.ItemsReady = len(ready)
	if len(ready) == 0 {
		return run
	}

	// Skip items already ingested, before any detail request.
	keys := make([]string, len(ready))
	for i, it := range ready {
		keys[i] = idempotencyKey(c, it.id)
	}
	known, err := p.repo.knownKeys(ctx, c.ProjectID, keys)
	if err != nil {
		problems = append(problems, "check known items: "+err.Error())
		return run
	}

	for i, it := range ready {
		if known[keys[i]] {
			continue
		}
		payload, err := p.payloadFor(ctx, cfg, sec, timeout, it.id, it.item)
		if err != nil {
			problems = append(problems, fmt.Sprintf("item %s: %s", it.id, err))
			continue
		}
		res, err := p.ingester.Ingest(ctx, ingest.Input{
			ProjectID: c.ProjectID, SourceConnectionID: &c.ID, Type: cfg.EventType,
			IdempotencyKey: keys[i], Payload: payload,
		})
		if err != nil {
			problems = append(problems, fmt.Sprintf("item %s: ingest: %s", it.id, ingestMessage(err)))
			continue
		}
		if !res.Duplicate {
			run.ItemsNew++
		}
	}
	return run
}

// payloadFor returns the event payload: the detail response when detail_url
// is set, otherwise the list item itself.
func (p *Poller) payloadFor(ctx context.Context, cfg connection.PollHTTPConfig, sec connection.PollHTTPSecret, timeout time.Duration, id string, item any) (json.RawMessage, error) {
	if cfg.DetailURL == "" {
		return json.Marshal(item)
	}
	detailURL := strings.ReplaceAll(cfg.DetailURL, "{id}", url.PathEscape(id))
	var detail json.RawMessage
	if err := p.getJSON(ctx, detailURL, sec.Headers, timeout, &detail); err != nil {
		return nil, fmt.Errorf("detail: %w", err)
	}
	return detail, nil
}

// getJSON GETs url and decodes a JSON response into dst.
func (p *Poller) getJSON(ctx context.Context, rawURL string, headers map[string]string, timeout time.Duration, dst any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Synapse")
	resp, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("timeout after %s", timeout)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("response is larger than %d MiB", maxResponseBytes>>20)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("response is not valid JSON: %w", err)
	}
	return nil
}

// itemsAt finds the item array: the whole response when path is empty.
func itemsAt(doc any, path string) ([]any, error) {
	v := doc
	if path != "" {
		var ok bool
		if v, ok = filter.Lookup(doc, path); !ok {
			return nil, fmt.Errorf("items_path %q is not in the list response", path)
		}
	}
	items, ok := v.([]any)
	if !ok {
		if path == "" {
			return nil, errors.New("the list response is not an array; set items_path")
		}
		return nil, fmt.Errorf("items_path %q is not an array", path)
	}
	return items, nil
}

// itemID reads the item's id as a string; numbers are formatted without exponent.
func itemID(item any, path string) (string, bool) {
	v, ok := filter.Lookup(item, path)
	if !ok {
		return "", false
	}
	switch v := v.(type) {
	case string:
		return v, v != ""
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	}
	return "", false
}

func idempotencyKey(c *connection.Connection, id string) string { return c.ID.String() + ":" + id }

func ingestMessage(err error) string {
	if ie, ok := errors.AsType[*ingest.InvalidError](err); ok {
		return ie.Error()
	}
	if errors.Is(err, ingest.ErrTooLarge) {
		return "payload is larger than 1 MiB"
	}
	return err.Error()
}
