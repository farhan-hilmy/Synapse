package connection

import (
	"encoding/json"
	"errors"
	"testing"
)

func fieldOf(err error) string {
	if fe, ok := errors.AsType[*FieldError](err); ok {
		return fe.Field
	}
	return ""
}

func TestNormalizeConfigDefaults(t *testing.T) {
	cases := []struct {
		kind Kind
		in   string
		want string
	}{
		{KindWebhookIn, `{"auth":"hmac_sha256","event_type":"app.order.created"}`,
			`{"auth":"hmac_sha256","signature_header":"X-Signature","event_type":"app.order.created"}`},
		{KindWebhookIn, `{"auth":"token","event_type_path":"type","idempotency_path":"id"}`,
			`{"auth":"token","event_type_path":"type","idempotency_path":"id"}`},
		{KindWebhookIn, `{"auth":"svix","event_type_path":"type","event_type_prefix":"resend.","idempotency_header":"svix-id"}`,
			`{"auth":"svix","event_type_path":"type","event_type_prefix":"resend.","idempotency_header":"svix-id"}`},
		{KindWebhookIn, `{"auth":"hmac_sha256","signature_header":"X-Hub-Signature-256","event_type_header":"X-GitHub-Event","event_type_prefix":"github.","idempotency_header":"X-GitHub-Delivery"}`,
			`{"auth":"hmac_sha256","signature_header":"X-Hub-Signature-256","event_type_header":"X-GitHub-Event","event_type_prefix":"github.","idempotency_header":"X-GitHub-Delivery"}`},
		{KindPollHTTP, `{"list_url":"http://127.0.0.1:7400/api/runs","id_path":"id","event_type":"entropy.run.finished",
			"ready":[{"path":"state","op":"eq","value":"done"}],"detail_url":"http://127.0.0.1:7400/api/runs/{id}"}`,
			`{"list_url":"http://127.0.0.1:7400/api/runs","items_path":"","id_path":"id","ready":[{"path":"state","op":"eq","value":"done"}],"detail_url":"http://127.0.0.1:7400/api/runs/{id}","event_type":"entropy.run.finished","interval_sec":30,"timeout_sec":10}`},
		{KindHTTPOut, `{"url":"https://ops.example.com/hook"}`,
			`{"url":"https://ops.example.com/hook","timeout_sec":10}`},
		{KindEmailOut, `{"provider":"resend"}`,
			`{"provider":"resend","allowed_recipient_domains":[],"timeout_sec":10}`},
		{KindEmailOut, `{"provider":"resend","from":"Acme <a@Acme.com>","reply_to":["s@acme.com"],"allowed_recipient_domains":[" Example.COM "]}`,
			`{"provider":"resend","from":"Acme \u003ca@Acme.com\u003e","reply_to":["s@acme.com"],"allowed_recipient_domains":["example.com"],"timeout_sec":10}`},
	}
	for _, tc := range cases {
		got, err := NormalizeConfig(tc.kind, json.RawMessage(tc.in))
		if err != nil {
			t.Errorf("%s %s: %v", tc.kind, tc.in, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.kind, got, tc.want)
		}
	}
}

func TestNormalizeConfigRejects(t *testing.T) {
	poll := func(extra string) string {
		return `{"list_url":"http://h/runs","id_path":"id","event_type":"e.t"` + extra + `}`
	}
	cases := []struct {
		kind  Kind
		in    string
		field string
	}{
		{KindHTTPOut, ``, "config"},
		{KindHTTPOut, `null`, "config"},
		{KindHTTPOut, `{"url":"https://h","extra":1}`, "config"},
		{KindHTTPOut, `{"url":"ftp://h"}`, "config.url"},
		{KindHTTPOut, `{"url":"/relative"}`, "config.url"},
		{KindHTTPOut, `{"url":"https://user:pw@h"}`, "config.url"},
		{KindHTTPOut, `{"url":"https://h","timeout_sec":61}`, "config.timeout_sec"},
		{KindWebhookIn, `{"auth":"basic","event_type":"e"}`, "config.auth"},
		{KindWebhookIn, `{"auth":"token","signature_header":"X-S","event_type":"e"}`, "config.signature_header"},
		{KindWebhookIn, `{"auth":"svix","signature_header":"X-S","event_type":"e"}`, "config.signature_header"},
		{KindWebhookIn, `{"auth":"svix256","event_type":"e"}`, "config.auth"},
		{KindWebhookIn, `{"auth":"hmac_sha256","signature_header":"Bad Header","event_type":"e"}`, "config.signature_header"},
		{KindWebhookIn, `{"auth":"token"}`, "config.event_type"},
		{KindWebhookIn, `{"auth":"token","event_type":"e","event_type_path":"type"}`, "config.event_type"},
		{KindWebhookIn, `{"auth":"token","event_type":"Bad Type"}`, "config.event_type"},
		{KindWebhookIn, `{"auth":"token","event_type":"e","event_type_header":"X-E"}`, "config.event_type"},
		{KindWebhookIn, `{"auth":"token","event_type_header":"Bad Header"}`, "config.event_type_header"},
		{KindWebhookIn, `{"auth":"token","event_type":"e","event_type_prefix":"p."}`, "config.event_type_prefix"},
		{KindWebhookIn, `{"auth":"token","event_type_header":"X-E","event_type_prefix":"Bad."}`, "config.event_type_prefix"},
		{KindWebhookIn, `{"auth":"token","event_type":"e","idempotency_path":"id","idempotency_header":"X-D"}`, "config.idempotency_path"},
		{KindWebhookIn, `{"auth":"token","event_type":"e","idempotency_header":"Bad Header"}`, "config.idempotency_header"},
		{KindPollHTTP, `{"id_path":"id","event_type":"e"}`, "config.list_url"},
		{KindPollHTTP, `{"list_url":"http://h/runs","event_type":"e"}`, "config.id_path"},
		{KindPollHTTP, `{"list_url":"http://h/runs","id_path":"id"}`, "config.event_type"},
		{KindPollHTTP, poll(`,"detail_url":"http://h/runs"`), "config.detail_url"},
		{KindPollHTTP, poll(`,"interval_sec":1`), "config.interval_sec"},
		{KindPollHTTP, poll(`,"items_path":".bad"`), "config.items_path"},
		{KindPollHTTP, poll(`,"ready":[{"path":"state","op":"gt","value":1}]`), "config.ready"},
		{KindEmailOut, `{}`, "config.provider"},
		{KindEmailOut, `{"provider":"smtp"}`, "config.provider"},
		{KindEmailOut, `{"provider":"resend","from":"not an address"}`, "config.from"},
		{KindEmailOut, `{"provider":"resend","reply_to":["ok@a.com","bad"]}`, "config.reply_to[1]"},
		{KindEmailOut, `{"provider":"resend","allowed_recipient_domains":["localhost"]}`, "config.allowed_recipient_domains[0]"},
		{KindEmailOut, `{"provider":"resend","allowed_recipient_domains":["@a.com"]}`, "config.allowed_recipient_domains[0]"},
		{KindEmailOut, `{"provider":"resend","api_key":"re_x"}`, "config"},
		{"smtp", `{}`, "kind"},
	}
	for _, tc := range cases {
		_, err := NormalizeConfig(tc.kind, json.RawMessage(tc.in))
		if got := fieldOf(err); got != tc.field {
			t.Errorf("%s %s: field = %q (err %v), want %q", tc.kind, tc.in, got, err, tc.field)
		}
	}
}

func TestPollPagination(t *testing.T) {
	base := `{"list_url":"http://h/runs","id_path":"id","event_type":"e.t","pagination":`
	ok := map[string]string{
		`{"type":"cursor","cursor_path":"next"}`:              `{"type":"cursor","param":"cursor","cursor_path":"next","max_pages":10}`,
		`{"type":"page"}`:                                     `{"type":"page","param":"page","start":1,"max_pages":10}`,
		`{"type":"page","param":"p","start":0,"max_pages":3}`: `{"type":"page","param":"p","start":1,"max_pages":3}`,
	}
	for in, want := range ok {
		out, err := NormalizeConfig(KindPollHTTP, json.RawMessage(base+in+`}`))
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		var cfg struct{ Pagination json.RawMessage }
		_ = json.Unmarshal(out, &cfg)
		if string(cfg.Pagination) != want {
			t.Errorf("%s:\n got %s\nwant %s", in, cfg.Pagination, want)
		}
	}
	bad := map[string]string{
		`{"type":"offset"}`:                             "config.pagination.type",
		`{"type":"cursor"}`:                             "config.pagination.cursor_path",
		`{"type":"cursor","cursor_path":"n","start":2}`: "config.pagination.start",
		`{"type":"page","cursor_path":"n"}`:             "config.pagination.cursor_path",
		`{"type":"page","start":-1}`:                    "config.pagination.start",
		`{"type":"page","max_pages":101}`:               "config.pagination.max_pages",
		`{"type":"page","param":"bad param"}`:           "config.pagination.param",
		`{"type":"page","extra":1}`:                     "config",
	}
	for in, field := range bad {
		_, err := NormalizeConfig(KindPollHTTP, json.RawMessage(base+in+`}`))
		if got := fieldOf(err); got != field {
			t.Errorf("%s: field = %q (err %v), want %q", in, got, err, field)
		}
	}
}

func TestValidateSecret(t *testing.T) {
	ok := []struct {
		kind Kind
		in   string
	}{
		{KindWebhookIn, `{"key":"0123456789abcdef"}`},
		{KindPollHTTP, `{"headers":{"Authorization":"Bearer x"}}`},
		{KindPollHTTP, `{}`},
		{KindHTTPOut, `{"signing_key":"0123456789abcdef","headers":{"X-Api-Key":"k"}}`},
		{KindEmailOut, `{"api_key":"re_0123456789abcdef"}`},
	}
	for _, tc := range ok {
		if _, err := ValidateSecret(tc.kind, json.RawMessage(tc.in)); err != nil {
			t.Errorf("%s %s: %v", tc.kind, tc.in, err)
		}
	}
	bad := []struct {
		kind  Kind
		in    string
		field string
	}{
		{KindWebhookIn, `{"key":"short"}`, "secret.key"},
		{KindWebhookIn, `{"token":"0123456789abcdef"}`, "secret"},
		{KindHTTPOut, `{"signing_key":"short"}`, "secret.signing_key"},
		{KindHTTPOut, `{"headers":{"Content-Type":"x"}}`, "secret.headers"},
		{KindHTTPOut, `{"headers":{"synapse-event-id":"x"}}`, "secret.headers"},
		{KindPollHTTP, `{"headers":{"Bad Name":"x"}}`, "secret.headers"},
		{KindPollHTTP, `{"headers":{"X-A":"line\nbreak"}}`, "secret.headers"},
		{KindEmailOut, `{}`, "secret.api_key"},
		{KindEmailOut, `{"api_key":"sk_0123456789abcdef"}`, "secret.api_key"},
		{KindEmailOut, `{"api_key":"re_short"}`, "secret.api_key"},
		{KindEmailOut, `{"api_key":"re_0123456789 abcdef"}`, "secret.api_key"},
	}
	for _, tc := range bad {
		_, err := ValidateSecret(tc.kind, json.RawMessage(tc.in))
		if got := fieldOf(err); got != tc.field {
			t.Errorf("%s %s: field = %q (err %v), want %q", tc.kind, tc.in, got, err, tc.field)
		}
	}
}

func TestCheckSecretFits(t *testing.T) {
	svix := json.RawMessage(`{"auth":"svix","event_type":"e"}`)
	hmacCfg := json.RawMessage(`{"auth":"hmac_sha256","event_type":"e"}`)
	good := []byte(`{"key":"whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"}`)
	for name, c := range map[string]struct {
		kind   Kind
		cfg    json.RawMessage
		secret []byte
		field  string
	}{
		"svix with whsec":       {KindWebhookIn, svix, good, ""},
		"svix with a plain key": {KindWebhookIn, svix, []byte(`{"key":"0123456789abcdef-plain"}`), "secret.key"},
		"svix, not base64":      {KindWebhookIn, svix, []byte(`{"key":"whsec_not!base64!at!all!"}`), "secret.key"},
		"svix, key too short":   {KindWebhookIn, svix, []byte(`{"key":"whsec_c2hvcnQ="}`), "secret.key"},
		"hmac with anything":    {KindWebhookIn, hmacCfg, []byte(`{"key":"0123456789abcdef-plain"}`), ""},
		"no secret":             {KindWebhookIn, svix, nil, ""},
		"other kind":            {KindHTTPOut, json.RawMessage(`{"url":"http://h/x"}`), []byte(`{}`), ""},
	} {
		if got := fieldOf(CheckSecretFits(c.kind, c.cfg, c.secret)); got != c.field {
			t.Errorf("%s: field %q, want %q", name, got, c.field)
		}
	}
}

func TestValidEventType(t *testing.T) {
	for _, s := range []string{"a", "entropy.run.finished", "app_x-1.y"} {
		if !ValidEventType(s) {
			t.Errorf("%q rejected", s)
		}
	}
	for _, s := range []string{"", ".a", "A", "a b", string(make([]byte, 129))} {
		if ValidEventType(s) {
			t.Errorf("%q accepted", s)
		}
	}
}
