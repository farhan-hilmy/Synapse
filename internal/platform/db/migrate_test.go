package db

import (
	"testing"
	"testing/fstest"
)

func TestLoadMigrationsSortsByName(t *testing.T) {
	fsys := fstest.MapFS{
		"0002_b.sql": {Data: []byte("SELECT 2")},
		"0001_a.sql": {Data: []byte("SELECT 1")},
		"README.md":  {Data: []byte("ignored")},
	}
	ms, err := LoadMigrations(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].Version != "0001_a" || ms[1].Version != "0002_b" || ms[0].SQL != "SELECT 1" {
		t.Fatalf("got %+v", ms)
	}
}

func TestLoadMigrationsRejectsBadNames(t *testing.T) {
	for _, name := range []string{"1_init.sql", "0001-init.sql", "0001_Init.sql"} {
		if _, err := LoadMigrations(fstest.MapFS{name: {Data: []byte("SELECT 1")}}); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
