package routing

import (
	"testing"

	"github.com/google/uuid"

	"synapse/internal/filter"
)

func TestRouteMatches(t *testing.T) {
	src, other := uuid.New(), uuid.New()
	typ := "entropy.run.finished"
	failed := filter.Filter{{Path: "payload.verdict", Op: filter.OpIn, Value: []any{"failed", "inconclusive"}}}
	doc := func(verdict string) any {
		return map[string]any{"type": typ, "payload": map[string]any{"verdict": verdict}}
	}

	cases := []struct {
		name   string
		route  Route
		source *uuid.UUID
		typ    string
		doc    any
		want   bool
	}{
		{"catch-all", Route{Enabled: true}, nil, "x", doc("passed"), true},
		{"disabled", Route{Enabled: false}, &src, typ, doc("failed"), false},
		{"source matches", Route{Enabled: true, SourceConnectionID: &src}, &src, typ, doc("x"), true},
		{"other source", Route{Enabled: true, SourceConnectionID: &src}, &other, typ, doc("x"), false},
		{"direct API vs source route", Route{Enabled: true, SourceConnectionID: &src}, nil, typ, doc("x"), false},
		{"type matches", Route{Enabled: true, EventType: &typ}, &src, typ, doc("x"), true},
		{"type differs", Route{Enabled: true, EventType: &typ}, &src, "other", doc("x"), false},
		{"filter passes", Route{Enabled: true, EventType: &typ, Filter: failed}, &src, typ, doc("failed"), true},
		{"filter fails", Route{Enabled: true, EventType: &typ, Filter: failed}, &src, typ, doc("passed"), false},
	}
	for _, tc := range cases {
		if got := tc.route.Matches(tc.source, tc.typ, tc.doc); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
