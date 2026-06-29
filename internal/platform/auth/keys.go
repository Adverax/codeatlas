package auth

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"

	"github.com/adverax/codeatlas/internal/platform/config"
)

// ParseRSAPrivateKey decodes a PEM-encoded RSA private key in either PKCS#1
// ("RSA PRIVATE KEY") or PKCS#8 ("PRIVATE KEY") form.
func ParseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("auth: no PEM block in RSA private key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("auth: parse RSA private key: %w", err)
	}
	key, ok := keyAny.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("auth: PEM key is %T, want *rsa.PrivateKey", keyAny)
	}
	return key, nil
}

// ParseRSAPublicKey decodes a PEM-encoded RSA public key in either PKIX
// ("PUBLIC KEY") or PKCS#1 ("RSA PUBLIC KEY") form.
func ParseRSAPublicKey(pemBytes []byte) (*rsa.PublicKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("auth: no PEM block in RSA public key")
	}
	if key, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return key, nil
	}
	keyAny, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("auth: parse RSA public key: %w", err)
	}
	key, ok := keyAny.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("auth: PEM key is %T, want *rsa.PublicKey", keyAny)
	}
	return key, nil
}

// Configured reports whether the auth section carries enough key material to
// stand up a Verifier. When false, the server runs in health-only mode and
// mounts no protected routes (no feature endpoints exist yet anyway).
func Configured(cfg config.AuthConfig) bool {
	switch SigningMethod(cfg.SigningMethod) {
	case HS256:
		return cfg.Secret != ""
	case RS256:
		return cfg.PublicKeyPEM != ""
	default:
		return false
	}
}

// VerifierFromConfig builds a Verifier from the platform auth configuration. It
// is the constructor the HTTP server uses to wire the gateway; bounded contexts
// receive the already-injected principal and never build a Verifier themselves.
func VerifierFromConfig(cfg config.AuthConfig) (*Verifier, error) {
	vc := VerifierConfig{
		Method: SigningMethod(cfg.SigningMethod),
		Issuer: cfg.Issuer,
		Leeway: cfg.ClockSkew,
	}
	switch SigningMethod(cfg.SigningMethod) {
	case HS256:
		vc.HMACSecret = []byte(cfg.Secret)
	case RS256:
		pub, err := ParseRSAPublicKey([]byte(cfg.PublicKeyPEM))
		if err != nil {
			return nil, err
		}
		vc.RSAPublicKey = pub
	default:
		return nil, fmt.Errorf("auth: unsupported signing method %q", cfg.SigningMethod)
	}
	return NewVerifier(vc)
}

// IssuerFromConfig builds an Issuer from the platform auth configuration. The
// token-issuing path (login/credential verification) is a later card; this
// constructor exists so that path and tooling reuse the same configuration.
func IssuerFromConfig(cfg config.AuthConfig) (*Issuer, error) {
	ic := IssuerConfig{
		Method: SigningMethod(cfg.SigningMethod),
		Issuer: cfg.Issuer,
		TTL:    cfg.TokenTTL,
	}
	switch SigningMethod(cfg.SigningMethod) {
	case HS256:
		ic.HMACSecret = []byte(cfg.Secret)
	case RS256:
		priv, err := ParseRSAPrivateKey([]byte(cfg.PrivateKeyPEM))
		if err != nil {
			return nil, err
		}
		ic.RSAPrivateKey = priv
	default:
		return nil, fmt.Errorf("auth: unsupported signing method %q", cfg.SigningMethod)
	}
	return NewIssuer(ic)
}
