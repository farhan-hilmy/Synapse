//go:build integration

package apitest

import (
	"encoding/json"
	"strings"
	"testing"
)

const testPlatformKey = "re_platform_test_key_0123456789"

// emailSettings changes a project's email settings as the admin.
func (a *api) emailSettings(projectID, body string) resp {
	a.t.Helper()
	return a.do("PATCH", "/v1/admin/projects/"+projectID, adminToken, body)
}

// setupPlatformEmail creates an email_out connection without a key, so it
// uses the platform email account, and a route of email.send events to it.
func (a *api) setupPlatformEmail(key, from string) (connID string) {
	a.t.Helper()
	c := a.must(a.do("POST", "/v1/connections", key, `{"name":"email","kind":"email_out",
		"config":{"provider":"resend","from":"`+from+`"}}`), 201)
	a.must(a.do("POST", "/v1/routes", key, `{"name":"email","event_type":"email.send","max_attempts":3,
		"destination_connection_id":"`+c.str("id")+`"}`), 201)
	return c.str("id")
}

func TestPlatformEmail(t *testing.T) {
	a := newAPIWith(t, apiOptions{platformEmail: true})
	f := newFakeResend(t)
	a.startEmailWorkers(f.srv.URL, testPlatformKey)
	acmeID, acme := a.newProject()
	noKey := `{"name":"email","kind":"email_out","config":{"provider":"resend","from":"Acme <n@acme.com>"}}`

	// Off by default: a connection without a key is refused.
	r := a.do("POST", "/v1/connections", acme, noKey)
	if a.must(r, 422).errField() != "secret" || !strings.Contains(r.body["error"].(map[string]any)["message"].(string), "platform_email") {
		t.Fatalf("platform email off: %v", r.body)
	}
	// Switched on, it still needs allowed senders.
	p := a.must(a.emailSettings(acmeID, `{"platform_email":true}`), 200)
	if p.body["platform_email"] != true || len(p.body["allowed_senders"].([]any)) != 0 {
		t.Fatalf("settings: %v", p.body)
	}
	if r := a.do("POST", "/v1/connections", acme, noKey); r.status != 422 || r.errField() != "secret" {
		t.Fatalf("no allowed senders: %d %v", r.status, r.body)
	}

	// Allowed senders are validated and normalized.
	for _, bad := range []string{`["Acme <n@acme.com>"]`, `["not a domain"]`, `["acme"]`, `"acme.com"`} {
		if r := a.emailSettings(acmeID, `{"allowed_senders":`+bad+`}`); r.status != 422 && r.status != 400 {
			t.Errorf("allowed_senders %s: %d %v", bad, r.status, r.body)
		}
	}
	p = a.must(a.emailSettings(acmeID, `{"allowed_senders":["Acme.com"," ALERTS@Notify.Example.org ","acme.com"]}`), 200)
	if got, _ := json.Marshal(p.body["allowed_senders"]); string(got) != `["acme.com","alerts@notify.example.org"]` {
		t.Fatalf("allowed_senders %s", got)
	}

	// Project keys can't change the settings, and can only read them.
	a.must(a.do("PATCH", "/v1/admin/projects/"+acmeID, acme, `{"platform_email":true}`), 401)
	if cur := a.must(a.do("GET", "/v1/project", acme, ""), 200); cur.body["platform_email"] != true {
		t.Fatalf("GET /v1/project: %v", cur.body)
	}

	// Now the connection can go without a key, and sends with the platform's.
	connID := a.setupPlatformEmail(acme, "Acme <n@acme.com>")
	if c := a.must(a.do("GET", "/v1/connections/"+connID, acme, ""), 200); c.body["has_secret"] != false {
		t.Fatalf("connection: %v", c.body)
	}
	slug := a.must(a.do("GET", "/v1/project", acme, ""), 200).str("slug")
	ok := a.sendEmail(acme, `{"to":"customer@example.com","subject":"Hi","text":"t"}`)
	eventually(t, "the email to be delivered", func() bool { return a.eventStatus(ok) == "delivered" })
	reqs := f.requests()
	if len(reqs) != 1 || reqs[0].auth != "Bearer "+testPlatformKey {
		t.Fatalf("requests to Resend: %+v", reqs)
	}
	if b, _ := json.Marshal(reqs[0].body); !strings.Contains(string(b), `{"name":"tenant","value":"`+slug+`"}`) {
		t.Fatalf("no tenant tag: %s", b)
	}
	// An exact address entry works too.
	alert := a.sendEmail(acme, `{"from":"Acme alerts <Alerts@notify.example.org>","to":"ops@example.com","subject":"s","text":"t"}`)
	eventually(t, "the alert to be delivered", func() bool { return a.eventStatus(alert) == "delivered" })

	// A sender outside the list fails at once, without reaching Resend:
	// another domain, a subdomain, another address at an address entry's domain.
	before := len(f.requests())
	for _, from := range []string{"n@beta.com", "n@mail.acme.com", "other@notify.example.org"} {
		id := a.sendEmail(acme, `{"from":"`+from+`","to":"c@example.com","subject":"s","text":"t"}`)
		eventually(t, "the email from "+from+" to fail", func() bool { return a.eventStatus(id) == "failed" })
		if d := a.deliveryOf(id); d.attempts != 1 || !strings.Contains(*d.lastError, "isn't one of the project's allowed senders") {
			t.Errorf("from %s: %d attempts, error %q", from, d.attempts, *d.lastError)
		}
	}

	// Another tenant on the platform account can't send as Acme.
	betaID, beta := a.newProject()
	a.must(a.emailSettings(betaID, `{"platform_email":true,"allowed_senders":["beta.com"]}`), 200)
	a.setupPlatformEmail(beta, "Beta <n@beta.com>")
	spoof := a.sendEmail(beta, `{"from":"Acme <n@acme.com>","to":"c@example.com","subject":"s","text":"t"}`)
	eventually(t, "the spoofed email to fail", func() bool { return a.eventStatus(spoof) == "failed" })
	if d := a.deliveryOf(spoof); !strings.Contains(*d.lastError, "n@acme.com isn't one of the project's allowed senders") {
		t.Errorf("spoof: %q", *d.lastError)
	}
	if n := len(f.requests()); n != before {
		t.Fatalf("refused senders reached Resend: %d requests", n-before)
	}

	// Switching platform email off stops the project's emails at once.
	a.must(a.emailSettings(acmeID, `{"platform_email":false}`), 200)
	off := a.sendEmail(acme, `{"to":"c@example.com","subject":"s","text":"t"}`)
	eventually(t, "the email to fail", func() bool { return a.eventStatus(off) == "failed" })
	if d := a.deliveryOf(off); d.attempts != 1 || !strings.Contains(*d.lastError, "isn't allowed to use the platform email account") {
		t.Errorf("after switching off: %d attempts, %q", d.attempts, *d.lastError)
	}

	// The platform key shows up nowhere in the API.
	for path, token := range map[string]string{
		"/v1/connections/" + connID: acme, "/v1/events/" + ok: acme, "/v1/events/" + off: acme, "/v1/project": acme,
		"/v1/events/" + spoof: beta, "/v1/admin/projects/" + acmeID: adminToken, "/v1/admin/projects": adminToken,
	} {
		raw, _ := json.Marshal(a.must(a.do("GET", path, token, ""), 200).body)
		if strings.Contains(string(raw), "re_platform") {
			t.Errorf("%s shows the platform key", path)
		}
	}
}

// Allowed senders apply to a project's own Resend key too.
func TestAllowedSendersWithOwnKey(t *testing.T) {
	a := newAPI(t)
	f := newFakeResend(t)
	a.startEmailWorkers(f.srv.URL, "")
	id, key := a.newProject()
	a.setupEmail(key, "", 3) // from Acme <n@acme.com>, with its own key

	a.must(a.emailSettings(id, `{"allowed_senders":["other.com"]}`), 200)
	refused := a.sendEmail(key, `{"to":"c@example.com","subject":"s","text":"t"}`)
	eventually(t, "the email to fail", func() bool { return a.eventStatus(refused) == "failed" })
	if d := a.deliveryOf(refused); !strings.Contains(*d.lastError, "n@acme.com isn't one of the project's allowed senders") {
		t.Fatalf("error %q", *d.lastError)
	}

	a.must(a.emailSettings(id, `{"allowed_senders":null}`), 200) // cleared: any sender again
	sent := a.sendEmail(key, `{"to":"c@example.com","subject":"s","text":"t"}`)
	eventually(t, "the email to be delivered", func() bool { return a.eventStatus(sent) == "delivered" })
	if reqs := f.requests(); len(reqs) != 1 || reqs[0].auth != "Bearer "+testResendKey {
		t.Fatalf("requests: %+v", reqs)
	}
}

// Without a platform email account, a connection without a key is refused
// with a message that says so.
func TestNoPlatformEmailAccount(t *testing.T) {
	a := newAPI(t)
	id, key := a.newProject()
	a.must(a.emailSettings(id, `{"platform_email":true,"allowed_senders":["acme.com"]}`), 200)
	r := a.do("POST", "/v1/connections", key, `{"name":"email","kind":"email_out","config":{"provider":"resend","from":"n@acme.com"}}`)
	if a.must(r, 422).errField() != "secret" || !strings.Contains(r.body["error"].(map[string]any)["message"].(string), "SYNAPSE_PLATFORM_EMAIL_API_KEY") {
		t.Fatalf("%v", r.body)
	}
}
