package credentials

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"errors"
	"fmt"
)

// ErrInvalidKey is returned when the configured key is not a 32-byte AES-256 key.
var ErrInvalidKey = errors.New("credentials: encryption key must be 32 bytes")

// AESGCMDecrypter opens nonce||ciphertext sealed with AES-256-GCM. The on-disk
// format is identical to the one CTX-001 produces when it encrypts the PAT at
// rest (12-byte random nonce prepended to the ciphertext), so the shared key
// decrypts tokens written by the project-management context.
type AESGCMDecrypter struct {
	aead cipher.AEAD
}

// NewAESGCMDecrypter builds a decrypter from a 32-byte key.
func NewAESGCMDecrypter(key []byte) (*AESGCMDecrypter, error) {
	if len(key) != 32 {
		return nil, ErrInvalidKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("credentials: new cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("credentials: new gcm: %w", err)
	}
	return &AESGCMDecrypter{aead: aead}, nil
}

// NewAESGCMDecrypterFromHex builds a decrypter from a 64-character hex key
// (CODEATLAS_PROJECTS_ENCRYPTION_KEY).
func NewAESGCMDecrypterFromHex(hexKey string) (*AESGCMDecrypter, error) {
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return nil, fmt.Errorf("credentials: decode hex key: %w", err)
	}
	return NewAESGCMDecrypter(key)
}

// Decrypt opens nonce||ciphertext.
func (d *AESGCMDecrypter) Decrypt(sealed []byte) ([]byte, error) {
	ns := d.aead.NonceSize()
	if len(sealed) < ns {
		return nil, errors.New("credentials: ciphertext too short")
	}
	nonce, ct := sealed[:ns], sealed[ns:]
	out, err := d.aead.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("credentials: decrypt: %w", err)
	}
	return out, nil
}
