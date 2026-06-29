package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/platform/config"
)

func TestConfigured(t *testing.T) {
	if Configured(config.AuthConfig{SigningMethod: "HS256"}) {
		t.Error("HS256 without secret should be unconfigured")
	}
	if !Configured(config.AuthConfig{SigningMethod: "HS256", Secret: "x"}) {
		t.Error("HS256 with secret should be configured")
	}
	if Configured(config.AuthConfig{SigningMethod: "RS256"}) {
		t.Error("RS256 without public key should be unconfigured")
	}
	if Configured(config.AuthConfig{SigningMethod: "bogus", Secret: "x"}) {
		t.Error("unknown method should be unconfigured")
	}
}

func TestFromConfig_HS256_RoundTrip(t *testing.T) {
	cfg := config.AuthConfig{SigningMethod: "HS256", Secret: "shared-secret", Issuer: "codeatlas", TokenTTL: time.Hour, ClockSkew: time.Minute}
	iss, err := IssuerFromConfig(cfg)
	if err != nil {
		t.Fatalf("IssuerFromConfig: %v", err)
	}
	ver, err := VerifierFromConfig(cfg)
	if err != nil {
		t.Fatalf("VerifierFromConfig: %v", err)
	}
	token, err := iss.Issue(Claims{UserID: "u", OrganizationID: "o", Role: RoleOwner})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if _, err := ver.Verify(token); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestFromConfig_RS256_RoundTrip(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	pubBytes, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("MarshalPKIX: %v", err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubBytes})

	cfg := config.AuthConfig{
		SigningMethod: "RS256",
		PrivateKeyPEM: string(privPEM),
		PublicKeyPEM:  string(pubPEM),
		Issuer:        "codeatlas",
		TokenTTL:      time.Hour,
		ClockSkew:     time.Minute,
	}
	iss, err := IssuerFromConfig(cfg)
	if err != nil {
		t.Fatalf("IssuerFromConfig: %v", err)
	}
	ver, err := VerifierFromConfig(cfg)
	if err != nil {
		t.Fatalf("VerifierFromConfig: %v", err)
	}
	token, err := iss.Issue(Claims{UserID: "u", OrganizationID: "o", Role: RoleMember})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if _, err := ver.Verify(token); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestParseRSAKeys_Errors(t *testing.T) {
	if _, err := ParseRSAPrivateKey([]byte("not pem")); err == nil {
		t.Error("ParseRSAPrivateKey: want error for non-PEM")
	}
	if _, err := ParseRSAPublicKey([]byte("not pem")); err == nil {
		t.Error("ParseRSAPublicKey: want error for non-PEM")
	}
}
