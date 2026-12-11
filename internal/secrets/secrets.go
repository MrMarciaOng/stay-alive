// Package secrets encrypts credentials (connection URLs, API keys, headers)
// before they are written to a remote database such as Neon.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const prefix = "enc:v1:"

var (
	// ErrNoKey is returned when an encrypted value is read without a key configured.
	ErrNoKey = errors.New("value is encrypted but STAY_ALIVE_ENCRYPTION_KEY is not set")
	// ErrPlaintext is returned when a key is configured but a stored secret is
	// not encrypted (e.g. it predates the key, or was written by someone
	// without the key).
	ErrPlaintext = errors.New("stored credential is not encrypted (run once with -encrypt-existing to migrate)")
)

// Box seals and opens strings with AES-256-GCM. A nil *Box is valid and
// stores values in plaintext.
type Box struct {
	aead cipher.AEAD
}

// New builds a Box from a base64-encoded 32-byte key, e.g. the output of
// `openssl rand -base64 32`. An empty key returns a nil Box (no encryption).
func New(key string) (*Box, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("STAY_ALIVE_ENCRYPTION_KEY must be 32 random bytes, base64-encoded (generate with: openssl rand -base64 32)")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, fmt.Errorf("init cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init gcm: %w", err)
	}
	return &Box{aead: aead}, nil
}

func (b *Box) Enabled() bool { return b != nil }

// Seal encrypts plain, binding it to context (e.g. "<target id>/url") so a
// ciphertext cannot be moved to another row or column. Empty strings and a
// nil Box pass through unchanged.
func (b *Box) Seal(plain, context string) (string, error) {
	if b == nil || plain == "" {
		return plain, nil
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	sealed := b.aead.Seal(nonce, nonce, []byte(plain), []byte(context))
	return prefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Open decrypts a value produced by Seal with the same context.
//
// With a key configured, non-empty plaintext values are rejected unless
// allowPlaintext is set, so someone with database access but no key cannot
// swap in their own URL and have the decrypted API key sent to it. Without a
// key, plaintext passes through and encrypted values return ErrNoKey.
func (b *Box) Open(value, context string, allowPlaintext bool) (string, error) {
	if !strings.HasPrefix(value, prefix) {
		if b != nil && value != "" && !allowPlaintext {
			return "", ErrPlaintext
		}
		return value, nil
	}
	if b == nil {
		return "", ErrNoKey
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(value, prefix))
	if err != nil {
		return "", fmt.Errorf("decode encrypted value: %w", err)
	}
	ns := b.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("encrypted value is truncated")
	}
	plain, err := b.aead.Open(nil, raw[:ns], raw[ns:], []byte(context))
	if err != nil {
		return "", errors.New("cannot decrypt value: wrong STAY_ALIVE_ENCRYPTION_KEY, or the value was tampered with")
	}
	return string(plain), nil
}
