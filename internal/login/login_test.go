package login

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"
	"time"
)

func TestTokens(t *testing.T) {
	a, ha := newToken()
	b, _ := newToken()
	if a == b || len(a) != 43 || strings.ContainsAny(a, "+/=") {
		t.Fatalf("tokens: %q %q", a, b)
	}
	want := sha256.Sum256([]byte(a))
	if !bytes.Equal(ha, want[:]) {
		t.Fatal("hash is not the token's SHA-256")
	}
	if h, ok := hashToken(a); !ok || !bytes.Equal(h, ha) {
		t.Fatal("a fresh token doesn't hash back")
	}
	for _, bad := range []string{"", "short", strings.Repeat("A", 42), strings.Repeat("A", 44), a[:42] + "!", a + "A"} {
		if _, ok := hashToken(bad); ok {
			t.Errorf("%q accepted as a token", bad)
		}
	}
}

func TestDefaults(t *testing.T) {
	s := New(nil, nil, nil, Options{PublicURL: "https://synapse.example.com/"})
	o := s.opts
	if o.LinkTTL != 15*time.Minute || o.IdleTTL != 12*time.Hour || o.MaxTTL != 7*24*time.Hour ||
		o.PerEmail != 5 || o.PerIP != 20 || o.PublicURL != "https://synapse.example.com" {
		t.Fatalf("defaults: %+v", o)
	}
}
