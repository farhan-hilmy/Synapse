package email

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSenderEntry(t *testing.T) {
	good := map[string]string{
		"acme.com":                  "acme.com",
		" Notify.Acme.COM ":         "notify.acme.com",
		"News@Acme.com":             "news@acme.com",
		"alerts@notify.example.org": "alerts@notify.example.org",
	}
	for in, want := range good {
		if got, err := SenderEntry(in); err != nil || got != want {
			t.Errorf("SenderEntry(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "acme", "Acme <n@acme.com>", "@acme.com", "n@acme", "*.acme.com", "a b@acme.com", "n@ac\nme.com"} {
		if got, err := SenderEntry(in); err == nil {
			t.Errorf("SenderEntry(%q) = %q, want an error", in, got)
		}
	}
}

func TestSenderAllowed(t *testing.T) {
	entries := []string{"acme.com", "alerts@notify.example.org"}
	for addr, want := range map[string]bool{
		"n@acme.com":                true,
		"N@ACME.com":                true,
		"alerts@notify.example.org": true,
		"Alerts@notify.example.org": true,
		"other@notify.example.org":  false, // an address entry doesn't allow its domain
		"n@mail.acme.com":           false, // nor does a domain allow its subdomains
		"n@acme.com.evil.io":        false,
		"n@beta.com":                false,
	} {
		if got := SenderAllowed(addr, entries); got != want {
			t.Errorf("SenderAllowed(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestParseChecksAllowedSenders(t *testing.T) {
	rules := Rules{AllowedSenders: []string{"acme.com"}}
	payload := json.RawMessage(`{"to":"c@example.com","subject":"s","text":"t"}`)
	if _, err := Parse(payload, Defaults{From: "Acme <n@acme.com>"}, rules); err != nil {
		t.Fatalf("allowed sender refused: %v", err)
	}
	_, err := Parse(payload, Defaults{From: "Beta <n@beta.com>"}, rules)
	if err == nil || !strings.HasPrefix(err.Error(), "from: n@beta.com isn't one of the project's allowed senders") {
		t.Fatalf("got %v", err)
	}
	if _, err := Parse(payload, Defaults{From: "n@beta.com"}, Rules{}); err != nil {
		t.Fatalf("no rules should allow any sender: %v", err)
	}
}
