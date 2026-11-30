package secrets

import (
	"bytes"
	"errors"
	"testing"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func mustSealer(t *testing.T, k []byte) *Sealer {
	t.Helper()
	s, err := NewSealer(k)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSealOpenRoundTrip(t *testing.T) {
	s := mustSealer(t, key(1))
	secret := []byte(`{"key":"hmac-secret"}`)
	sealed := s.Seal(secret, []byte("conn-1"))

	if bytes.Contains(sealed, secret) {
		t.Fatal("sealed value contains the plaintext")
	}
	got, err := s.Open(sealed, []byte("conn-1"))
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

func TestSealUsesFreshNonce(t *testing.T) {
	s := mustSealer(t, key(1))
	a, b := s.Seal([]byte("x"), nil), s.Seal([]byte("x"), nil)
	if bytes.Equal(a, b) {
		t.Fatal("sealing the same value twice gave identical output")
	}
}

func TestOpenRejects(t *testing.T) {
	s := mustSealer(t, key(1))
	sealed := s.Seal([]byte("secret"), []byte("conn-1"))

	tampered := bytes.Clone(sealed)
	tampered[len(tampered)-1] ^= 0xff
	badVersion := bytes.Clone(sealed)
	badVersion[0] = 9

	cases := map[string]struct {
		sealer *Sealer
		value  []byte
		owner  string
	}{
		"wrong key":   {mustSealer(t, key(2)), sealed, "conn-1"},
		"wrong owner": {s, sealed, "conn-2"},
		"tampered":    {s, tampered, "conn-1"},
		"bad version": {s, badVersion, "conn-1"},
		"truncated":   {s, sealed[:10], "conn-1"},
		"empty":       {s, nil, "conn-1"},
	}
	for name, tc := range cases {
		if _, err := tc.sealer.Open(tc.value, []byte(tc.owner)); !errors.Is(err, ErrOpen) {
			t.Errorf("%s: err = %v, want ErrOpen", name, err)
		}
	}
}

func TestNewSealerRejectsBadKey(t *testing.T) {
	if _, err := NewSealer(make([]byte, 16)); err == nil {
		t.Fatal("expected an error for a 16-byte key")
	}
}
