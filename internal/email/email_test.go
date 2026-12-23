package email

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseFillsDefaults(t *testing.T) {
	m, err := Parse(json.RawMessage(`{"to":"a@example.com","subject":"Hi","text":"Hello"}`),
		Defaults{From: "Acme <n@acme.com>", ReplyTo: []string{"s@acme.com"}}, Rules{})
	if err != nil {
		t.Fatal(err)
	}
	if m.From != "Acme <n@acme.com>" || len(m.To) != 1 || m.To[0] != "a@example.com" || m.ReplyTo[0] != "s@acme.com" {
		t.Fatalf("%+v", m)
	}
	// The payload's own values win.
	m, err = Parse(json.RawMessage(`{"from":"b@acme.com","to":["a@example.com"],"reply_to":"r@acme.com","subject":"Hi","html":"<p>x</p>"}`),
		Defaults{From: "n@acme.com", ReplyTo: []string{"s@acme.com"}}, Rules{})
	if err != nil || m.From != "b@acme.com" || m.ReplyTo[0] != "r@acme.com" {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestParseRejects(t *testing.T) {
	ok := `"from":"n@acme.com","subject":"Hi","text":"x"`
	many := make([]string, 51)
	for i := range many {
		many[i] = `"u@example.com"`
	}
	cases := []struct {
		payload, rulesDomain, field string
	}{
		{`{"to":["a@example.com"],"subject":"Hi","text":"x"}`, "", "from"},
		{`{` + ok + `}`, "", "to"},
		{`{` + ok + `,"to":[]}`, "", "to"},
		{`{` + ok + `,"to":["not an address"]}`, "", "to[0]"},
		{`{` + ok + `,"to":["a@localhost"]}`, "", "to[0]"},
		{`{` + ok + `,"to":["a@example.com"],"cc":["x"]}`, "", "cc[0]"},
		{`{` + ok + `,"to":[` + strings.Join(many, ",") + `]}`, "", "to"},
		{`{` + ok + `,"to":["a@example.com"],"bcc":["b@other.com"]}`, "example.com", "bcc[0]"},
		{`{` + ok + `,"to":["a@example.com"],"reply_to":["bad"]}`, "", "reply_to[0]"},
		{`{"from":"n@acme.com","to":["a@example.com"],"text":"x"}`, "", "subject"},
		{`{"from":"n@acme.com","to":["a@example.com"],"subject":"a\nb","text":"x"}`, "", "subject"},
		{`{"from":"n@acme.com","to":["a@example.com"],"subject":"Hi"}`, "", "text"},
		{`{` + ok + `,"to":["a@example.com"],"headers":{"Bcc":"x@evil.com"}}`, "", "headers"},
		{`{` + ok + `,"to":["a@example.com"],"headers":{"Bad Name":"x"}}`, "", "headers"},
		{`{` + ok + `,"to":["a@example.com"],"tags":{"tenant":"other"}}`, "", "tags"},
		{`{` + ok + `,"to":["a@example.com"],"tags":{"kind":"has space"}}`, "", "tags"},
		{`{` + ok + `,"to":["a@example.com"],"body":"typo"}`, "", "payload"},
		{`{` + ok + `,"to":42}`, "", "payload"},
		{`{"from":"n@acme.com\r\nBcc: x@evil.com","to":["a@example.com"],"subject":"Hi","text":"x"}`, "", "from"},
	}
	for _, tc := range cases {
		var rules Rules
		if tc.rulesDomain != "" {
			rules.AllowedRecipientDomains = []string{tc.rulesDomain}
		}
		_, err := Parse(json.RawMessage(tc.payload), Defaults{}, rules)
		var e *Error
		if !errors.As(err, &e) || e.Field != tc.field {
			t.Errorf("%s: err %v, want field %q", tc.payload, err, tc.field)
		}
	}
}

func TestAllowedRecipientDomainsMatchExactly(t *testing.T) {
	rules := Rules{AllowedRecipientDomains: []string{"example.com"}}
	if _, err := Parse(json.RawMessage(`{"from":"n@acme.com","to":["A <a@EXAMPLE.com>"],"subject":"s","text":"t"}`), Defaults{}, rules); err != nil {
		t.Fatalf("same domain, other case: %v", err)
	}
	for _, to := range []string{"a@sub.example.com", "a@example.com.evil.net", "a@notexample.com"} {
		if _, err := Parse(json.RawMessage(`{"from":"n@acme.com","to":["`+to+`"],"subject":"s","text":"t"}`), Defaults{}, rules); err == nil {
			t.Errorf("%s was allowed", to)
		}
	}
}

func TestResendRequest(t *testing.T) {
	var got struct {
		path, auth, idem, ua, ctype string
		body                        map[string]any
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.auth, got.idem = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key")
		got.ua, got.ctype = r.Header.Get("User-Agent"), r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got.body)
		_, _ = w.Write([]byte(`{"id":"email_123"}`))
	}))
	defer srv.Close()

	m, err := Parse(json.RawMessage(`{"from":"Acme <n@acme.com>","to":"a@example.com","bcc":["b@example.com"],
		"subject":"Hi","html":"<p>x</p>","headers":{"X-Entity-Ref-ID":"42"},"tags":{"z":"1","kind":"receipt"}}`), Defaults{}, Rules{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := Resend{Client: srv.Client(), BaseURL: srv.URL + "/", APIKey: "re_key"}.Send(context.Background(), "delivery-1", "acme shop!", m)
	if err != nil || res.Status != 200 || string(res.Body) != `{"id":"email_123"}` {
		t.Fatalf("%+v %v", res, err)
	}
	if got.path != "/emails" || got.auth != "Bearer re_key" || got.idem != "delivery-1" || got.ua == "" || got.ctype != "application/json" {
		t.Fatalf("request %+v", got)
	}
	b, _ := json.Marshal(got.body)
	want := `{"bcc":["b@example.com"],"from":"Acme \u003cn@acme.com\u003e","headers":{"X-Entity-Ref-ID":"42"},"html":"\u003cp\u003ex\u003c/p\u003e",` +
		`"subject":"Hi","tags":[{"name":"kind","value":"receipt"},{"name":"z","value":"1"},{"name":"tenant","value":"acmeshop"}],"to":["a@example.com"]}`
	if string(b) != want {
		t.Fatalf("body\n got %s\nwant %s", b, want)
	}
}

func TestResendErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"statusCode":403,"name":"validation_error","message":"The acme.com domain is not verified."}`))
	}))
	defer srv.Close()
	m, _ := Parse(json.RawMessage(`{"from":"n@acme.com","to":"a@example.com","subject":"s","text":"t"}`), Defaults{}, Rules{})
	res, err := Resend{Client: srv.Client(), BaseURL: srv.URL, APIKey: "re_key"}.Send(context.Background(), "d", "t", m)
	if err != nil || res.Status != 403 || res.ErrName != "validation_error" {
		t.Fatalf("%+v %v", res, err)
	}
	if want := "Resend: HTTP 403 Forbidden (validation_error): The acme.com domain is not verified."; res.Describe() != want {
		t.Fatalf("%q", res.Describe())
	}

	srv.Close()
	if _, err := (Resend{Client: srv.Client(), BaseURL: srv.URL, APIKey: "re_key"}).Send(context.Background(), "d", "t", m); err == nil {
		t.Fatal("closed server: no error")
	}
}
