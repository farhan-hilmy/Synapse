package project

import (
	"bytes"
	"strings"
	"testing"
)

func TestNewToken(t *testing.T) {
	token, prefix, hash := newToken()
	if !looksLikeToken(token) {
		t.Fatalf("token %q has the wrong shape", token)
	}
	if prefix != token[:12] || !strings.HasPrefix(prefix, "syn_") {
		t.Fatalf("prefix %q is not the first 12 characters of the token", prefix)
	}
	if !bytes.Equal(hash, hashToken(token)) {
		t.Fatal("hash does not match the token")
	}
	other, _, _ := newToken()
	if other == token {
		t.Fatal("two tokens are equal")
	}
}

func TestBase62FixedWidth(t *testing.T) {
	if got := base62(make([]byte, 32)); got != strings.Repeat("0", tokenBodyLen) {
		t.Fatalf("all-zero input = %q", got)
	}
	if got := base62(bytes.Repeat([]byte{0xff}, 32)); len(got) != tokenBodyLen {
		t.Fatalf("max input has %d chars, want %d", len(got), tokenBodyLen)
	}
}

func TestLooksLikeToken(t *testing.T) {
	good, _, _ := newToken()
	bad := []string{"", "syn_short", "abc_" + good[4:], good + "x", good[:len(good)-1] + "!"}
	for _, s := range bad {
		if looksLikeToken(s) {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestValidateSlug(t *testing.T) {
	for _, s := range []string{"entropy", "ab", "a1-b2", strings.Repeat("a", 63)} {
		if msg := validateSlug(s); msg != "" {
			t.Errorf("%q rejected: %s", s, msg)
		}
	}
	for _, s := range []string{"", "a", "-ab", "Entropy", "a_b", "a b", strings.Repeat("a", 64)} {
		if validateSlug(s) == "" {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestValidateName(t *testing.T) {
	if validateName("name", "Entropy") != "" || validateName("name", strings.Repeat("é", 200)) != "" {
		t.Error("valid names rejected")
	}
	for _, s := range []string{"", "   ", strings.Repeat("a", 201)} {
		if validateName("name", s) == "" {
			t.Errorf("%q accepted", s)
		}
	}
}
