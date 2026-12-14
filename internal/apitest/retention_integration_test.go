//go:build integration

package apitest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"synapse/internal/platform/dbtest"
	"synapse/internal/retention"
)

// failingStorage can't delete anything.
type failingStorage struct{}

func (failingStorage) Delete(context.Context, string) error { return errors.New("storage down") }

func (a *api) age(table, column, id string, days int) {
	a.t.Helper()
	_, err := dbtest.Pool(a.t).Exec(context.Background(),
		`UPDATE `+table+` SET `+column+` = now() - make_interval(days => $2) WHERE id::text = $1`, id, days)
	if err != nil {
		a.t.Fatal(err)
	}
}

func (a *api) exists(table, id string) bool {
	a.t.Helper()
	var n int
	if err := dbtest.Pool(a.t).QueryRow(context.Background(),
		`SELECT count(*) FROM `+table+` WHERE id::text = $1`, id).Scan(&n); err != nil {
		a.t.Fatal(err)
	}
	return n == 1
}

func TestRetention(t *testing.T) {
	store := dbtest.S3(t)
	a := newAPI(t)
	ctx := context.Background()
	pool := dbtest.Pool(t)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Project A keeps 1 day; project B keeps the default 30.
	key := a.newProjectKey()
	pid := a.must(a.do("GET", "/v1/project", key, ""), 200).str("id")
	a.must(a.do("PATCH", "/v1/admin/projects/"+pid, adminToken, `{"retention_days":1}`), 200)
	other := a.newProjectKey()

	// A delivered event, with a delivery and an attempt.
	rcv := newReceiver(t)
	a.setupRoute(key, rcv, 3, "")
	a.startWorkers()
	delivered := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202).str("event_id")
	eventually(t, "event delivered", func() bool { return a.eventStatus(delivered) == "delivered" })
	deliveryID := a.deliveryOf(delivered).id

	// The other events are ingested with no route to deliver to.
	routes := items(a.must(a.do("GET", "/v1/routes", key, ""), 200))
	a.must(a.do("PATCH", "/v1/routes/"+routes[0]["id"].(string), key, `{"enabled":false}`), 200)
	oldNoRoute := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202).str("event_id")
	recent := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202).str("event_id")
	oldPending := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202).str("event_id")
	if _, err := pool.Exec(ctx, `UPDATE msg.events SET status = 'pending', completed_at = NULL WHERE id = $1`, oldPending); err != nil {
		t.Fatal(err)
	}
	otherOld := a.must(a.do("POST", "/v1/events", other, `{"type":"app.x","payload":{}}`), 202).str("event_id")
	for _, id := range []string{delivered, oldNoRoute, oldPending, otherOld} {
		a.age("msg.events", "received_at", id, 2)
	}

	// Poll runs: one old, one recent.
	app := newFakeApp(t)
	conn := a.pollConnection(key, app, "")
	a.pollNow(key, conn)
	a.pollNow(key, conn)
	var runIDs []string
	rows, _ := pool.Query(ctx, `SELECT id::text FROM ops.poll_runs WHERE connection_id = $1 ORDER BY id`, conn)
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		runIDs = append(runIDs, id)
	}
	rows.Close()
	if len(runIDs) != 2 {
		t.Fatalf("poll runs = %v", runIDs)
	}
	a.age("ops.poll_runs", "started_at", runIDs[0], 2)

	// An old succeeded export, with its file in storage.
	srv := exportAPI(t, store, 0)
	startExportWorker(t, store)
	_, created, _, _ := call(t, srv, "POST", "/v1/exports", key, `{"format":"csv","query":{}}`)
	exportID := created["export_id"].(string)
	waitExport(t, srv, key, exportID, "succeeded")
	var objectKey string
	if err := pool.QueryRow(ctx, `SELECT object_key FROM report.artifacts WHERE export_id = $1`, exportID).Scan(&objectKey); err != nil {
		t.Fatal(err)
	}
	a.age("report.exports", "requested_at", exportID, 2)

	// 1. Storage can't delete: everything else goes, the export and its file stay.
	res, ran, err := retention.New(pool, failingStorage{}, quiet, retention.Options{BatchSize: 2}).RunOnce(ctx)
	if err != nil || !ran {
		t.Fatalf("run with failing storage: ran=%v err=%v", ran, err)
	}
	if res.FilesFailed < 1 || !a.exists("report.exports", exportID) {
		t.Fatalf("export should be kept when its file can't be deleted: %+v", res)
	}

	for id, keep := range map[string]bool{delivered: false, oldNoRoute: false, recent: true, oldPending: true, otherOld: true} {
		if got := a.exists("msg.events", id); got != keep {
			t.Errorf("event %s: exists=%v, want %v", id, got, keep)
		}
	}
	if a.exists("msg.deliveries", deliveryID) {
		t.Error("the delivered event's delivery was not deleted with it")
	}
	var attempts int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM ops.delivery_attempts WHERE delivery_id = $1`, deliveryID).Scan(&attempts)
	if attempts != 0 {
		t.Errorf("%d delivery attempts left behind", attempts)
	}
	if a.exists("ops.poll_runs", runIDs[0]) || !a.exists("ops.poll_runs", runIDs[1]) {
		t.Error("poll runs: the old one should go and the recent one stay")
	}

	// 2. Storage works: the export and its file go.
	res, _, err = retention.New(pool, store, quiet, retention.Options{BatchSize: 2}).RunOnce(ctx)
	if err != nil || res.Files < 1 {
		t.Fatalf("run with storage: %+v %v", res, err)
	}
	if a.exists("report.exports", exportID) {
		t.Fatal("old export not deleted")
	}
	if body, err := store.Open(ctx, objectKey); err == nil {
		body.Close()
		t.Fatal("export file still in storage")
	}
}

// Only one instance runs the job at a time.
func TestRetentionRunsOnceAtATime(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.Pool(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, int64(0x53594e5245544e)); err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, int64(0x53594e5245544e)) //nolint:errcheck

	_, ran, err := retention.New(pool, failingStorage{}, slog.New(slog.NewTextHandler(io.Discard, nil)), retention.Options{}).
		RunOnce(ctx)
	if err != nil || ran {
		t.Fatalf("ran=%v err=%v; want it to skip while another run holds the lock", ran, err)
	}
}
