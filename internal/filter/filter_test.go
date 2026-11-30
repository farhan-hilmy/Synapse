package filter

import (
	"encoding/json"
	"errors"
	"testing"
)

func doc(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func mustParse(t *testing.T, s string) Filter {
	t.Helper()
	f, err := Parse(json.RawMessage(s))
	if err != nil {
		t.Fatalf("Parse(%s): %v", s, err)
	}
	return f
}

func TestMatch(t *testing.T) {
	event := doc(t, `{
		"type": "entropy.run.finished",
		"payload": {"verdict": "failed", "attempts": 3, "ok": false, "reason": null,
		            "tags": ["chaos", "redis"], "nested": {"deep": {"x": 1}}}
	}`)
	cases := []struct {
		filter string
		want   bool
	}{
		{`[]`, true},
		{`null`, true},
		{`[{"path":"payload.verdict","op":"eq","value":"failed"}]`, true},
		{`[{"path":"payload.verdict","op":"eq","value":"passed"}]`, false},
		{`[{"path":"payload.attempts","op":"eq","value":3}]`, true},
		{`[{"path":"payload.attempts","op":"eq","value":"3"}]`, false}, // no type coercion
		{`[{"path":"payload.ok","op":"eq","value":false}]`, true},
		{`[{"path":"payload.verdict","op":"neq","value":"passed"}]`, true},
		{`[{"path":"payload.missing","op":"neq","value":"x"}]`, true},
		{`[{"path":"payload.verdict","op":"in","value":["failed","inconclusive"]}]`, true},
		{`[{"path":"payload.verdict","op":"in","value":["passed"]}]`, false},
		{`[{"path":"payload.missing","op":"in","value":["x"]}]`, false},
		{`[{"path":"payload.verdict","op":"exists"}]`, true},
		{`[{"path":"payload.reason","op":"exists"}]`, false}, // null is not "exists"
		{`[{"path":"payload.missing","op":"exists"}]`, false},
		{`[{"path":"payload.tags.1","op":"eq","value":"redis"}]`, true},
		{`[{"path":"payload.tags.9","op":"exists"}]`, false},
		{`[{"path":"payload.nested.deep.x","op":"eq","value":1}]`, true},
		{`[{"path":"payload.verdict.x","op":"exists"}]`, false}, // path through a string
		{`[{"path":"payload.nested","op":"eq","value":{"deep":{"x":1}}}]`, true},
		// AND: every condition must hold.
		{`[{"path":"type","op":"eq","value":"entropy.run.finished"},{"path":"payload.verdict","op":"eq","value":"failed"}]`, true},
		{`[{"path":"type","op":"eq","value":"entropy.run.finished"},{"path":"payload.verdict","op":"eq","value":"passed"}]`, false},
	}
	for _, tc := range cases {
		if got := mustParse(t, tc.filter).Match(event); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.filter, got, tc.want)
		}
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]string{
		`{"path":"a","op":"eq","value":1}`:          "", // not an array
		`[{"path":"","op":"eq","value":1}]`:         "path",
		`[{"path":".a","op":"eq","value":1}]`:       "path",
		`[{"path":"a..b","op":"eq","value":1}]`:     "path",
		`[{"path":"a","op":"gt","value":1}]`:        "op",
		`[{"path":"a","op":"eq"}]`:                  "value",
		`[{"path":"a","op":"in","value":"x"}]`:      "value",
		`[{"path":"a","op":"exists","value":true}]`: "value",
	}
	for in, field := range cases {
		_, err := Parse(json.RawMessage(in))
		if err == nil {
			t.Errorf("%s: accepted", in)
			continue
		}
		var fe *Error
		if field != "" && (!errors.As(err, &fe) || fe.Field != field) {
			t.Errorf("%s: err = %v, want field %q", in, err, field)
		}
	}
}

func TestParseLimitsConditions(t *testing.T) {
	f := make(Filter, maxConditions+1)
	for i := range f {
		f[i] = Condition{Path: "a", Op: OpExists}
	}
	if f.Validate() == nil {
		t.Fatal("too many conditions accepted")
	}
}
