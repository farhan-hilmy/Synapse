//go:build integration

package project

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"synapse/internal/platform/dbtest"
	"synapse/internal/platform/httpx"
)

func newProject(t *testing.T, s *Store) Project {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	p, err := s.CreateProject(context.Background(), Project{ID: id, Slug: "t-" + id.String()[24:], Name: "test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStoreProjects(t *testing.T) {
	ctx := context.Background()
	s := NewStore(dbtest.Pool(t))

	p := newProject(t, s)
	if p.CreatedAt.IsZero() {
		t.Fatal("created_at not returned")
	}
	if _, err := s.CreateProject(ctx, Project{ID: uuid.Must(uuid.NewV7()), Slug: p.Slug, Name: "dup"}, nil); !errors.Is(err, ErrSlugTaken) {
		t.Fatalf("duplicate slug: err = %v", err)
	}
	got, err := s.GetProject(ctx, p.ID)
	if err != nil || got.Slug != p.Slug {
		t.Fatalf("GetProject = %+v, %v", got, err)
	}
	if got.CreatedAt.Location() != time.UTC {
		t.Fatalf("created_at is in %s, want UTC", got.CreatedAt.Location())
	}
	if _, err := s.GetProject(ctx, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing project: err = %v", err)
	}
}

func TestStoreListProjectsPaginates(t *testing.T) {
	ctx := context.Background()
	s := NewStore(dbtest.Pool(t))
	for range 3 {
		newProject(t, s)
	}

	// Walk the full list two at a time; every id must appear exactly once, newest first.
	seen := map[uuid.UUID]bool{}
	var cursor *httpx.Cursor
	var last time.Time
	for {
		rows, err := s.ListProjects(ctx, 2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		page := httpx.NewPage(rows, 2, func(p Project) httpx.Cursor { return httpx.Cursor{At: p.CreatedAt, ID: p.ID.String()} })
		for _, p := range page.Items {
			if seen[p.ID] {
				t.Fatalf("project %s returned twice", p.ID)
			}
			if !last.IsZero() && p.CreatedAt.After(last) {
				t.Fatal("projects are not newest first")
			}
			seen[p.ID], last = true, p.CreatedAt
		}
		if page.NextCursor == nil {
			break
		}
		cursor = &httpx.Cursor{At: page.Items[len(page.Items)-1].CreatedAt, ID: page.Items[len(page.Items)-1].ID.String()}
	}
	if len(seen) < 3 {
		t.Fatalf("saw %d projects, want at least 3", len(seen))
	}
}

func TestStoreAPIKeys(t *testing.T) {
	ctx := context.Background()
	s := NewStore(dbtest.Pool(t))
	p, other := newProject(t, s), newProject(t, s)

	token, prefix, hash := newToken()
	k, err := s.CreateAPIKey(ctx, APIKey{ID: uuid.Must(uuid.NewV7()), ProjectID: p.ID, Name: "k", Prefix: prefix}, hash)
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.Authenticate(ctx, hashToken(token))
	if err != nil || got.ProjectID != p.ID {
		t.Fatalf("Authenticate = %+v, %v", got, err)
	}
	keys, err := s.ListAPIKeys(ctx, p.ID)
	if err != nil || len(keys) != 1 || keys[0].LastUsedAt == nil {
		t.Fatalf("ListAPIKeys = %+v, %v (last_used_at should be set after use)", keys, err)
	}

	// Another project can't see or revoke the key.
	if keys, _ := s.ListAPIKeys(ctx, other.ID); len(keys) != 0 {
		t.Fatalf("other project sees %d keys", len(keys))
	}
	if err := s.RevokeAPIKey(ctx, other.ID, k.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke via other project: err = %v", err)
	}

	if err := s.RevokeAPIKey(ctx, p.ID, k.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeAPIKey(ctx, p.ID, k.ID); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	if _, err := s.Authenticate(ctx, hashToken(token)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked key authenticated: err = %v", err)
	}
}
