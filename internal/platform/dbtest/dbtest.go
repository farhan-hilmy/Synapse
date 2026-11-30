// Package dbtest gives integration tests a migrated Postgres pool.
//
// Tests using it need the `integration` build tag and SYNAPSE_TEST_DATABASE_URL
// pointing at a disposable database (deploy/compose.yaml provides one). Tests
// create uniquely named rows rather than truncating, so they can run in parallel.
package dbtest

import (
	"context"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"synapse"
	"synapse/internal/platform/db"
)

var (
	once    sync.Once
	pool    *pgxpool.Pool
	initErr error
)

// Pool returns a shared pool with every migration applied, or skips the test
// when SYNAPSE_TEST_DATABASE_URL is not set.
func Pool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("SYNAPSE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SYNAPSE_TEST_DATABASE_URL is not set")
	}
	once.Do(func() {
		ctx := context.Background()
		pool, initErr = db.Open(ctx, url)
		if initErr != nil {
			return
		}
		ms, err := db.LoadMigrations(synapse.Migrations())
		if err != nil {
			initErr = err
			return
		}
		_, initErr = db.Migrate(ctx, pool, ms)
	})
	if initErr != nil {
		t.Fatal(initErr)
	}
	return pool
}
