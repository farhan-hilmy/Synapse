//go:build integration

package db

import (
	"context"
	"os"
	"sync"
	"testing"

	"synapse"
)

// Runs against the Postgres from deploy/compose.yaml:
//
//	SYNAPSE_TEST_DATABASE_URL=postgres://synapse:synapse@localhost:55432/synapse?sslmode=disable \
//	  go test -tags integration ./...
func testDatabaseURL(t *testing.T) string {
	url := os.Getenv("SYNAPSE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SYNAPSE_TEST_DATABASE_URL is not set")
	}
	return url
}

func TestMigrateCreatesSchemasAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	pool, err := Open(ctx, testDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	ms, err := LoadMigrations(synapse.Migrations())
	if err != nil {
		t.Fatal(err)
	}

	// Several instances starting at once must not apply a migration twice.
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for range 3 {
		wg.Go(func() {
			if _, err := Migrate(ctx, pool, ms); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	ran, err := Migrate(ctx, pool, ms)
	if err != nil {
		t.Fatal(err)
	}
	if len(ran) != 0 {
		t.Fatalf("second run applied %v, want nothing", ran)
	}

	for _, schema := range []string{"core", "msg", "ops", "report"} {
		var exists bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)`, schema).Scan(&exists)
		if err != nil || !exists {
			t.Errorf("schema %s missing (err %v)", schema, err)
		}
	}
}
