// Package secrets seals connection credentials at rest with AES-256-GCM.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
)

// version is the first byte of every sealed value, so the format (or the
// key) can change later while old values stay readable.
const version byte = 1

// ErrOpen means a value could not be opened: wrong key, wrong owner, or tampering.
// It deliberately doesn't say which.
var ErrOpen = errors.New("secrets: cannot open sealed value")

// Sealer encrypts and decrypts small secrets with one master key.
type Sealer struct{ aead cipher.AEAD }

// NewSealer takes the 32-byte master key (SYNAPSE_MASTER_KEY).
func NewSealer(key []byte) (*Sealer, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("secrets: master key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead}, nil
}

// Seal encrypts plaintext. owner (for example a connection id) is bound to the
// result as associated data: the value only opens for the same owner, so a
// sealed secret copied onto another row is useless.
//
// Format: version (1 byte) || nonce (12 bytes) || ciphertext+tag.
func (s *Sealer) Seal(plaintext, owner []byte) []byte {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(fmt.Sprintf("secrets: read random nonce: %v", err)) // crypto/rand never fails on supported platforms
	}
	out := make([]byte, 0, 1+len(nonce)+len(plaintext)+s.aead.Overhead())
	out = append(out, version)
	out = append(out, nonce...)
	return s.aead.Seal(out, nonce, plaintext, owner)
}

// Open decrypts a value produced by Seal for the same owner.
func (s *Sealer) Open(sealed, owner []byte) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(sealed) < 1+n+s.aead.Overhead() || sealed[0] != version {
		return nil, ErrOpen
	}
	plaintext, err := s.aead.Open(nil, sealed[1:1+n], sealed[1+n:], owner)
	if err != nil {
		return nil, ErrOpen
	}
	return plaintext, nil
}
