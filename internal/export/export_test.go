package export

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSafeCell(t *testing.T) {
	cases := map[string]string{
		"":              "",
		"failed":        "failed",
		"=HYPERLINK(1)": "'=HYPERLINK(1)",
		"+cmd":          "'+cmd",
		"@SUM(A1)":      "'@SUM(A1)",
		"-x":            "'-x",
		"-5":            "-5",
		"-1.25e3":       "-1.25e3",
		"\tleading tab": "'\tleading tab",
		"a=b":           "a=b",
	}
	for in, want := range cases {
		if got := safeCell(in); got != want {
			t.Errorf("safeCell(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCell(t *testing.T) {
	cases := []struct {
		v    any
		want string
	}{
		{nil, ""}, {"x", "x"}, {42.0, "42"}, {12345678901.0, "12345678901"}, {0.5, "0.5"},
		{true, "true"}, {map[string]any{"a": 1.0}, `{"a":1}`}, {[]any{"a"}, `["a"]`},
	}
	for _, tc := range cases {
		if got := cell(tc.v); got != tc.want {
			t.Errorf("cell(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

var sample = row{
	ID: uuid.MustParse("01a22c00-0000-7000-8000-000000000001"), Type: "entropy.run.finished", Status: "failed",
	ReceivedAt: time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC),
	Payload:    json.RawMessage(`{"experiment":"redis-down","verdict":"failed","reason":"=cmd","attempts":3}`),
}

func TestCSVWithFields(t *testing.T) {
	var buf bytes.Buffer
	w, err := newWriter(FormatCSV, &buf, []string{"payload.experiment", "payload.verdict", "payload.reason", "payload.attempts", "payload.missing", "type"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.write(sample); err != nil {
		t.Fatal(err)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	recs, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	wantHeader := "event_id,type,status,received_at,payload.experiment,payload.verdict,payload.reason,payload.attempts,payload.missing,type"
	if strings.Join(recs[0], ",") != wantHeader {
		t.Fatalf("header = %v", recs[0])
	}
	want := []string{sample.ID.String(), "entropy.run.finished", "failed", "2026-11-30T03:00:00Z", "redis-down", "failed", "'=cmd", "3", "", "entropy.run.finished"}
	if strings.Join(recs[1], "|") != strings.Join(want, "|") {
		t.Fatalf("row =\n %v\nwant\n %v", recs[1], want)
	}
}

func TestCSVWithoutFieldsHasPayloadColumn(t *testing.T) {
	var buf bytes.Buffer
	w, _ := newWriter(FormatCSV, &buf, nil)
	_ = w.write(sample)
	_ = w.close()
	recs, _ := csv.NewReader(&buf).ReadAll()
	if recs[0][4] != "payload" || recs[1][4] != string(sample.Payload) {
		t.Fatalf("records = %v", recs)
	}
}

func TestJSONLines(t *testing.T) {
	var buf bytes.Buffer
	w, _ := newWriter(FormatJSON, &buf, nil)
	_ = w.write(sample)
	_ = w.write(sample)
	_ = w.close()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines", len(lines))
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != sample.ID.String() || got["payload"].(map[string]any)["verdict"] != "failed" {
		t.Fatalf("line = %s", lines[0])
	}
}

func TestValidate(t *testing.T) {
	from, to := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if err := validate(FormatCSV, Query{Type: "entropy.run.finished"}, []string{"payload.verdict"}); err != nil {
		t.Fatalf("valid request: %v", err)
	}
	cases := []struct {
		format Format
		q      Query
		fields []string
		field  string
	}{
		{"xlsx", Query{}, nil, "format"},
		{FormatCSV, Query{Type: "Bad Type"}, nil, "query.type"},
		{FormatCSV, Query{Status: "lost"}, nil, "query.status"},
		{FormatCSV, Query{From: &from, To: &to}, nil, "query.from"},
		{FormatJSON, Query{}, []string{"payload.x"}, "fields"},
		{FormatCSV, Query{}, []string{"payload..x"}, "fields"},
		{FormatCSV, Query{}, make([]string, 51), "fields"},
	}
	for _, tc := range cases {
		err := validate(tc.format, tc.q, tc.fields)
		fe, ok := err.(*FieldError)
		if !ok || fe.Field != tc.field {
			t.Errorf("%s %+v %v: err = %v, want field %s", tc.format, tc.q, tc.fields, err, tc.field)
		}
	}
}
