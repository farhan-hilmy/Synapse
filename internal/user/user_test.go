package user

import (
	"strings"
	"testing"
)

func TestNormalizeEmail(t *testing.T) {
	for in, want := range map[string]string{
		"ana@example.com":     "ana@example.com",
		" Ana@Example.COM ":   "ana@example.com",
		"ops+alerts@acme.dev": "ops+alerts@acme.dev",
	} {
		if got, ok := NormalizeEmail(in); !ok || got != want {
			t.Errorf("NormalizeEmail(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "ana", "ana@", "@example.com", "Ana <ana@example.com>", "ana@example", "a b@example.com", "ana@exa\nmple.com"} {
		if got, ok := NormalizeEmail(in); ok {
			t.Errorf("NormalizeEmail(%q) = %q, want refused", in, got)
		}
	}
}

func TestValidName(t *testing.T) {
	if n, ok := validName("  Ana Lima "); !ok || n != "Ana Lima" {
		t.Errorf("got %q %v", n, ok)
	}
	if _, ok := validName(""); !ok {
		t.Error("an empty name is allowed")
	}
	for _, bad := range []string{strings.Repeat("x", maxNameLen+1), "Ana\nLima"} {
		if _, ok := validName(bad); ok {
			t.Errorf("%q should be refused", bad)
		}
	}
}
