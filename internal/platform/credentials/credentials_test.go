package credentials_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"io"
	"testing"

	"github.com/adverax/codeatlas/internal/platform/credentials"
)

func TestProjectIDFromRef(t *testing.T) {
	ok, err := credentials.ProjectIDFromRef("repository_connections/proj-123")
	if err != nil || ok != "proj-123" {
		t.Fatalf("ProjectIDFromRef = %q, %v; want proj-123, nil", ok, err)
	}
	for _, bad := range []string{"", "proj-123", "repository_connections/", "repository_connections/a/b", "other/proj"} {
		if _, err := credentials.ProjectIDFromRef(bad); !errors.Is(err, credentials.ErrMalformedRef) {
			t.Errorf("ProjectIDFromRef(%q) err = %v, want ErrMalformedRef", bad, err)
		}
	}
}

// sealAESGCM mimics how CTX-001 encrypts the PAT at rest: nonce||ciphertext.
func sealAESGCM(t *testing.T, key, plaintext []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatal(err)
	}
	return aead.Seal(nonce, nonce, plaintext, nil)
}

// TestAESGCMDecrypter_RoundTrip proves the platform decrypter opens ciphertext in
// the exact format CTX-001 produces, so the shared key resolves real tokens.
func TestAESGCMDecrypter_RoundTrip(t *testing.T) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		t.Fatal(err)
	}
	sealed := sealAESGCM(t, key, []byte("ghp_secrettoken"))

	dec, err := credentials.NewAESGCMDecrypter(key)
	if err != nil {
		t.Fatalf("NewAESGCMDecrypter: %v", err)
	}
	out, err := dec.Decrypt(sealed)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if string(out) != "ghp_secrettoken" {
		t.Errorf("Decrypt = %q, want ghp_secrettoken", out)
	}
}

func TestNewAESGCMDecrypter_RejectsShortKey(t *testing.T) {
	if _, err := credentials.NewAESGCMDecrypter(make([]byte, 16)); !errors.Is(err, credentials.ErrInvalidKey) {
		t.Errorf("err = %v, want ErrInvalidKey", err)
	}
}

// fakeDecrypter lets us exercise the resolver's ref parsing without a database.
type fakeDecrypter struct{}

func (fakeDecrypter) Decrypt(b []byte) ([]byte, error) { return b, nil }

func TestPgResolver_RejectsMalformedRef(t *testing.T) {
	// nil pool is never reached: the malformed ref is rejected before any query.
	r := credentials.NewPgResolver(nil, fakeDecrypter{})
	if _, err := r.Resolve(context.Background(), "bogus-ref"); !errors.Is(err, credentials.ErrMalformedRef) {
		t.Errorf("Resolve(bogus) err = %v, want ErrMalformedRef", err)
	}
}
