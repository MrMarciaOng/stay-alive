package secrets

import (
	"strings"
	"testing"
)

const (
	keyA = "XlNpKhafwWna1evUwBAGRH6A7ITz7Veno3Rli4W3G1s="
	keyB = "JG1yGhEmLjLyAsf9vTc3mgAWcEU9ynur2IWv2vUEiuo="
)

func TestSealOpenRoundTrip(t *testing.T) {
	b, err := New(keyA)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := b.Seal("rediss://default:pw@x.upstash.io:6379", "tgt_1/url")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, prefix) || strings.Contains(sealed, "pw@") {
		t.Fatalf("value not encrypted: %q", sealed)
	}
	plain, err := b.Open(sealed, "tgt_1/url", false)
	if err != nil || plain != "rediss://default:pw@x.upstash.io:6379" {
		t.Fatalf("round trip failed: %q, %v", plain, err)
	}
	// Ciphertext moved to another row/column must not decrypt.
	if _, err := b.Open(sealed, "tgt_2/url", false); err == nil {
		t.Fatal("ciphertext must be bound to its context")
	}
}

func TestKeyMustBeStrong(t *testing.T) {
	for _, bad := range []string{"just a passphrase", "c2hvcnQ="} {
		if _, err := New(bad); err == nil {
			t.Fatalf("New(%q) should reject non-32-byte keys", bad)
		}
	}
}

func TestOpenEdgeCases(t *testing.T) {
	var none *Box
	if v, err := none.Seal("plain", "x"); err != nil || v != "plain" {
		t.Fatalf("nil box should pass through, got %q %v", v, err)
	}
	if v, err := none.Open("legacy-plaintext", "x", false); err != nil || v != "legacy-plaintext" {
		t.Fatalf("plaintext should open unchanged without a key, got %q %v", v, err)
	}

	a, _ := New(keyA)
	sealed, _ := a.Seal("secret", "x")
	if _, err := none.Open(sealed, "x", false); err != ErrNoKey {
		t.Fatalf("want ErrNoKey without a key, got %v", err)
	}
	b, _ := New(keyB)
	if _, err := b.Open(sealed, "x", false); err == nil {
		t.Fatal("wrong key must fail to decrypt")
	}

	// With a key, plaintext is refused unless explicitly migrating.
	if _, err := a.Open("https://attacker.example", "x", false); err != ErrPlaintext {
		t.Fatalf("want ErrPlaintext, got %v", err)
	}
	if v, err := a.Open("https://legacy.example", "x", true); err != nil || v != "https://legacy.example" {
		t.Fatalf("migration mode should accept plaintext, got %q %v", v, err)
	}
	if v, err := a.Open("", "x", false); err != nil || v != "" {
		t.Fatalf("empty values are always fine, got %q %v", v, err)
	}
}
