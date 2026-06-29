package repository

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// ErrInvalidKey is returned when an AES-256 key is not exactly 32 bytes.
var ErrInvalidKey = errors.New("repository: encryption key must be 32 bytes")

// ErrCipherUnavailable is returned by UnavailableCipher when no encryption key is
// configured. A repository connection (which carries a PAT) cannot be created
// without an at-rest cipher.
var ErrCipherUnavailable = errors.New("repository: PAT encryption key not configured")

// Cipher encrypts and decrypts the personal access token at rest. The plaintext
// PAT must never be persisted (FR-001, NFR-005).
type Cipher interface {
	Encrypt(plaintext []byte) ([]byte, error)
	Decrypt(ciphertext []byte) ([]byte, error)
}

// AESGCMCipher is an AES-256-GCM authenticated cipher. The 12-byte random nonce
// is prepended to the ciphertext.
type AESGCMCipher struct {
	aead cipher.AEAD
}

// NewAESGCMCipher builds a cipher from a 32-byte key.
func NewAESGCMCipher(key []byte) (*AESGCMCipher, error) {
	if len(key) != 32 {
		return nil, ErrInvalidKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("repository: new cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("repository: new gcm: %w", err)
	}
	return &AESGCMCipher{aead: aead}, nil
}

// NewAESGCMCipherFromHex builds a cipher from a 64-character hex-encoded key.
func NewAESGCMCipherFromHex(hexKey string) (*AESGCMCipher, error) {
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return nil, fmt.Errorf("repository: decode hex key: %w", err)
	}
	return NewAESGCMCipher(key)
}

// Encrypt seals plaintext, returning nonce||ciphertext.
func (c *AESGCMCipher) Encrypt(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("repository: read nonce: %w", err)
	}
	return c.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Decrypt opens nonce||ciphertext produced by Encrypt.
func (c *AESGCMCipher) Decrypt(sealed []byte) ([]byte, error) {
	ns := c.aead.NonceSize()
	if len(sealed) < ns {
		return nil, errors.New("repository: ciphertext too short")
	}
	nonce, ct := sealed[:ns], sealed[ns:]
	out, err := c.aead.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("repository: decrypt: %w", err)
	}
	return out, nil
}

// UnavailableCipher is a null cipher used when no key is configured; every call
// fails so a misconfigured deployment cannot silently store a plaintext PAT.
type UnavailableCipher struct{}

func (UnavailableCipher) Encrypt([]byte) ([]byte, error) { return nil, ErrCipherUnavailable }
func (UnavailableCipher) Decrypt([]byte) ([]byte, error) { return nil, ErrCipherUnavailable }
