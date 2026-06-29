package repository

import (
	"bytes"
	"crypto/rand"
	"errors"
	"testing"
)

func newTestCipher(t *testing.T) Cipher {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	c, err := NewAESGCMCipher(key)
	if err != nil {
		t.Fatalf("NewAESGCMCipher: %v", err)
	}
	return c
}

func TestAESGCMCipher_RoundTrip(t *testing.T) {
	c := newTestCipher(t)
	pat := []byte("ghp_supersecrettoken")

	sealed, err := c.Encrypt(pat)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if bytes.Contains(sealed, pat) {
		t.Fatalf("ciphertext leaks plaintext PAT")
	}

	got, err := c.Decrypt(sealed)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !bytes.Equal(got, pat) {
		t.Fatalf("round-trip mismatch: got %q want %q", got, pat)
	}
}

func TestNewAESGCMCipher_BadKey(t *testing.T) {
	if _, err := NewAESGCMCipher(make([]byte, 16)); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("err = %v, want ErrInvalidKey", err)
	}
}

func TestNewConnection(t *testing.T) {
	c := newTestCipher(t)
	tests := []struct {
		name    string
		url     string
		token   string
		wantErr error
	}{
		{"ok", "https://github.com/acme/repo", "ghp_x", nil},
		{"missing url", "  ", "ghp_x", ErrRepositoryURLRequired},
		{"missing token", "https://github.com/acme/repo", " ", ErrTokenRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := NewConnection("p-1", tt.url, "main", tt.token, c)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				return
			}
			if len(conn.EncryptedToken) == 0 {
				t.Fatalf("token not encrypted")
			}
			tok, err := conn.Token(c)
			if err != nil || tok != tt.token {
				t.Fatalf("decrypt token = %q,%v want %q", tok, err, tt.token)
			}
		})
	}
}

func TestUnavailableCipher_Fails(t *testing.T) {
	_, err := NewConnection("p-1", "https://github.com/acme/repo", "main", "ghp_x", UnavailableCipher{})
	if !errors.Is(err, ErrCipherUnavailable) {
		t.Fatalf("err = %v, want ErrCipherUnavailable", err)
	}
}
