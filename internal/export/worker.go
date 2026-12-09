package export

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"time"

	"github.com/google/uuid"
)

// Storage is the object storage the worker uploads to and downloads come from.
type Storage interface {
	Upload(ctx context.Context, key, path, contentType string) error
	PresignGet(ctx context.Context, key string, expiry time.Duration, filename string) (*url.URL, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

// Options tune the worker. Zero values take the defaults.
type Options struct {
	Tick        time.Duration // how often to look for work (default 2 s)
	Lease       time.Duration // how long a build may run (default 10 min)
	RetryDelay  time.Duration // wait before retrying a failed build (default 30 s)
	MaxAttempts int           // builds tried before failing (default 3)
	MaxRows     int           // events per export (default 100 000)
}

func (o *Options) defaults() {
	if o.Tick <= 0 {
		o.Tick = 2 * time.Second
	}
	if o.Lease <= 0 {
		o.Lease = 10 * time.Minute
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = 30 * time.Second
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.MaxRows <= 0 {
		o.MaxRows = DefaultMaxRows
	}
}

// Worker builds queued exports one at a time.
type Worker struct {
	repo  *Repo
	store Storage
	log   *slog.Logger
	opts  Options
}

func NewWorker(repo *Repo, store Storage, log *slog.Logger, opts Options) *Worker {
	opts.defaults()
	return &Worker{repo: repo, store: store, log: log, opts: opts}
}

// Run builds exports until ctx is cancelled; a build in progress finishes first.
func (w *Worker) Run(ctx context.Context) {
	t := time.NewTicker(w.opts.Tick)
	defer t.Stop()
	for {
		for ctx.Err() == nil {
			e, err := w.repo.claim(ctx, w.opts.Lease)
			if err != nil {
				if ctx.Err() == nil {
					w.log.Error("claim export", "error", err)
				}
				break
			}
			if e == nil {
				break
			}
			w.process(context.WithoutCancel(ctx), e)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// errTooManyRows can't be fixed by retrying.
var errTooManyRows = errors.New("too many rows")

func (w *Worker) process(ctx context.Context, e *Export) {
	art, n, err := w.build(ctx, e)
	if err == nil {
		if err = w.repo.succeed(ctx, e, art, n); err == nil {
			return
		}
		err = fmt.Errorf("record result: %w", err)
	}

	final := e.Attempts >= w.opts.MaxAttempts || errors.Is(err, errTooManyRows)
	msg := err.Error()
	if errors.Is(err, errTooManyRows) {
		msg = fmt.Sprintf("the query selects more than %d events; narrow it with query.type, query.from or query.to", w.opts.MaxRows)
	} else if final {
		msg += fmt.Sprintf(" (after %d attempts)", e.Attempts)
	}
	w.log.Warn("export failed", "export_id", e.ID, "attempt", e.Attempts, "final", final, "error", msg)
	if err := w.repo.fail(ctx, e, msg, final, w.opts.RetryDelay); err != nil {
		w.log.Error("record export failure", "export_id", e.ID, "error", err)
	}
}

// countingWriter counts bytes.
type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

// build writes the file to a temporary path, uploads it and describes it.
func (w *Worker) build(ctx context.Context, e *Export) (Artifact, int, error) {
	f, err := os.CreateTemp("", "synapse-export-*")
	if err != nil {
		return Artifact{}, 0, fmt.Errorf("create temporary file: %w", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()

	hash, size := sha256.New(), &countingWriter{}
	out, err := newWriter(e.Format, io.MultiWriter(f, hash, size), e.Fields)
	if err != nil {
		return Artifact{}, 0, fmt.Errorf("write file: %w", err)
	}
	n, err := w.repo.eachRow(ctx, e.ProjectID, e.Query, out.write)
	if err != nil {
		return Artifact{}, 0, fmt.Errorf("read events: %w", err)
	}
	if n > w.opts.MaxRows {
		return Artifact{}, 0, errTooManyRows
	}
	if err := out.close(); err != nil {
		return Artifact{}, 0, fmt.Errorf("write file: %w", err)
	}
	if err := f.Close(); err != nil {
		return Artifact{}, 0, fmt.Errorf("write file: %w", err)
	}

	art := Artifact{
		ID:          uuid.Must(uuid.NewV7()),
		ObjectKey:   fmt.Sprintf("projects/%s/exports/%s.%s", e.ProjectID, e.ID, e.Format.ext()),
		ContentType: e.Format.contentType(),
		SizeBytes:   size.n,
		SHA256:      hex.EncodeToString(hash.Sum(nil)),
	}
	if err := w.store.Upload(ctx, art.ObjectKey, f.Name(), art.ContentType); err != nil {
		return Artifact{}, 0, fmt.Errorf("object storage unavailable: %w", err)
	}
	return art, n, nil
}
