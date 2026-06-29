package auth

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SigningMethod is the JWT "alg". RS256 is preferred for deployments where the
// verifier (gateway) must not hold signing capability; HS256 is supported for
// single-process / development setups.
type SigningMethod string

const (
	// HS256 is HMAC-SHA256 with a shared secret.
	HS256 SigningMethod = "HS256"
	// RS256 is RSASSA-PKCS1-v1_5 over SHA-256 with an asymmetric key pair.
	RS256 SigningMethod = "RS256"
)

// Token-validation errors. Verify returns these as wrapped sentinels so callers
// can distinguish (e.g. expired vs tampered) in tests, while the gateway maps
// every one of them uniformly to 401 and never echoes the detail to the client
// (no information leak — NFR-005).
var (
	// ErrMalformedToken is returned for a token that is not three base64url
	// segments of valid JSON.
	ErrMalformedToken = errors.New("auth: malformed token")
	// ErrUnexpectedAlg defends against algorithm-confusion and "alg:none"
	// attacks: the header alg must equal the configured method.
	ErrUnexpectedAlg = errors.New("auth: unexpected signing algorithm")
	// ErrInvalidSignature indicates the signature did not verify.
	ErrInvalidSignature = errors.New("auth: invalid token signature")
	// ErrTokenExpired indicates exp is in the past beyond the allowed leeway.
	ErrTokenExpired = errors.New("auth: token expired")
	// ErrInvalidIssuer indicates iss did not match the expected issuer.
	ErrInvalidIssuer = errors.New("auth: invalid issuer")
)

const jwtType = "JWT"

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

var b64 = base64.RawURLEncoding

// Issuer signs Claims into compact-serialized JWTs. It is safe for concurrent
// use. Construct via NewIssuer.
type Issuer struct {
	method  SigningMethod
	hmacKey []byte
	rsaKey  *rsa.PrivateKey
	issuer  string
	ttl     time.Duration
	now     func() time.Time
}

// IssuerConfig configures an Issuer. Exactly one key material field must be set,
// matching Method.
type IssuerConfig struct {
	Method        SigningMethod
	HMACSecret    []byte          // required for HS256
	RSAPrivateKey *rsa.PrivateKey // required for RS256
	Issuer        string          // "iss" stamped on every token
	TTL           time.Duration   // token lifetime when Claims.ExpiresAt is zero
	Now           func() time.Time
}

// NewIssuer validates the configuration and returns an Issuer.
func NewIssuer(cfg IssuerConfig) (*Issuer, error) {
	if cfg.TTL <= 0 {
		return nil, fmt.Errorf("auth: issuer TTL must be > 0")
	}
	i := &Issuer{method: cfg.Method, issuer: cfg.Issuer, ttl: cfg.TTL, now: cfg.Now}
	if i.now == nil {
		i.now = func() time.Time { return time.Now().UTC() }
	}
	switch cfg.Method {
	case HS256:
		if len(cfg.HMACSecret) == 0 {
			return nil, fmt.Errorf("auth: HS256 issuer requires a non-empty secret")
		}
		i.hmacKey = cfg.HMACSecret
	case RS256:
		if cfg.RSAPrivateKey == nil {
			return nil, fmt.Errorf("auth: RS256 issuer requires a private key")
		}
		i.rsaKey = cfg.RSAPrivateKey
	default:
		return nil, fmt.Errorf("auth: unsupported signing method %q", cfg.Method)
	}
	return i, nil
}

// Issue signs claims into a JWT. Issuer, IssuedAt, and ExpiresAt are filled from
// the Issuer configuration when the caller leaves them zero. The claims are
// validated before signing so the Issuer never mints an untrustworthy token.
func (i *Issuer) Issue(claims Claims) (string, error) {
	now := i.now()
	if claims.Issuer == "" {
		claims.Issuer = i.issuer
	}
	if claims.IssuedAt.IsZero() {
		claims.IssuedAt = now
	}
	if claims.ExpiresAt.IsZero() {
		claims.ExpiresAt = now.Add(i.ttl)
	}
	if err := claims.validate(); err != nil {
		return "", err
	}

	header, err := json.Marshal(jwtHeader{Alg: string(i.method), Typ: jwtType})
	if err != nil {
		return "", fmt.Errorf("auth: marshal header: %w", err)
	}
	payload, err := json.Marshal(claims.toWire())
	if err != nil {
		return "", fmt.Errorf("auth: marshal claims: %w", err)
	}

	signingInput := b64.EncodeToString(header) + "." + b64.EncodeToString(payload)
	sig, err := i.sign([]byte(signingInput))
	if err != nil {
		return "", err
	}
	return signingInput + "." + b64.EncodeToString(sig), nil
}

func (i *Issuer) sign(signingInput []byte) ([]byte, error) {
	switch i.method {
	case HS256:
		mac := hmac.New(sha256.New, i.hmacKey)
		mac.Write(signingInput)
		return mac.Sum(nil), nil
	case RS256:
		sum := sha256.Sum256(signingInput)
		return rsa.SignPKCS1v15(rand.Reader, i.rsaKey, crypto.SHA256, sum[:])
	default:
		return nil, fmt.Errorf("auth: unsupported signing method %q", i.method)
	}
}

// Verifier validates JWTs and returns trusted Claims. It is safe for concurrent
// use. Construct via NewVerifier.
type Verifier struct {
	method  SigningMethod
	hmacKey []byte
	rsaPub  *rsa.PublicKey
	issuer  string
	leeway  time.Duration
	now     func() time.Time
}

// VerifierConfig configures a Verifier.
type VerifierConfig struct {
	Method       SigningMethod
	HMACSecret   []byte         // required for HS256
	RSAPublicKey *rsa.PublicKey // required for RS256
	// Issuer, when non-empty, is required to match the token's "iss".
	Issuer string
	// Leeway absorbs small clock skew between issuer and verifier when checking
	// expiry.
	Leeway time.Duration
	Now    func() time.Time
}

// NewVerifier validates the configuration and returns a Verifier.
func NewVerifier(cfg VerifierConfig) (*Verifier, error) {
	if cfg.Leeway < 0 {
		return nil, fmt.Errorf("auth: verifier leeway must be >= 0")
	}
	v := &Verifier{method: cfg.Method, issuer: cfg.Issuer, leeway: cfg.Leeway, now: cfg.Now}
	if v.now == nil {
		v.now = func() time.Time { return time.Now().UTC() }
	}
	switch cfg.Method {
	case HS256:
		if len(cfg.HMACSecret) == 0 {
			return nil, fmt.Errorf("auth: HS256 verifier requires a non-empty secret")
		}
		v.hmacKey = cfg.HMACSecret
	case RS256:
		if cfg.RSAPublicKey == nil {
			return nil, fmt.Errorf("auth: RS256 verifier requires a public key")
		}
		v.rsaPub = cfg.RSAPublicKey
	default:
		return nil, fmt.Errorf("auth: unsupported signing method %q", cfg.Method)
	}
	return v, nil
}

// Verify checks the token's algorithm, signature, issuer, and expiry, then
// returns the validated claims. All failures return a wrapped sentinel error
// and an empty Claims; no partial/untrusted claims are ever returned.
func (v *Verifier) Verify(token string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, fmt.Errorf("%w: expected 3 segments", ErrMalformedToken)
	}

	headerBytes, err := b64.DecodeString(parts[0])
	if err != nil {
		return Claims{}, fmt.Errorf("%w: header not base64url", ErrMalformedToken)
	}
	var header jwtHeader
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return Claims{}, fmt.Errorf("%w: header not JSON", ErrMalformedToken)
	}
	// Pin the algorithm to the configured method. This rejects "alg":"none" and
	// HS/RS confusion attacks before any signature work is done.
	if header.Alg != string(v.method) {
		return Claims{}, fmt.Errorf("%w: got %q want %q", ErrUnexpectedAlg, header.Alg, v.method)
	}

	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		return Claims{}, fmt.Errorf("%w: signature not base64url", ErrMalformedToken)
	}
	signingInput := []byte(parts[0] + "." + parts[1])
	if err := v.verifySignature(signingInput, sig); err != nil {
		return Claims{}, err
	}

	payloadBytes, err := b64.DecodeString(parts[1])
	if err != nil {
		return Claims{}, fmt.Errorf("%w: payload not base64url", ErrMalformedToken)
	}
	var wire wireClaims
	if err := json.Unmarshal(payloadBytes, &wire); err != nil {
		return Claims{}, fmt.Errorf("%w: payload not JSON", ErrMalformedToken)
	}
	claims := wire.toClaims()

	if v.issuer != "" && claims.Issuer != v.issuer {
		return Claims{}, fmt.Errorf("%w: got %q", ErrInvalidIssuer, claims.Issuer)
	}
	if v.now().After(claims.ExpiresAt.Add(v.leeway)) {
		return Claims{}, ErrTokenExpired
	}
	if err := claims.validate(); err != nil {
		return Claims{}, err
	}
	return claims, nil
}

func (v *Verifier) verifySignature(signingInput, sig []byte) error {
	switch v.method {
	case HS256:
		mac := hmac.New(sha256.New, v.hmacKey)
		mac.Write(signingInput)
		// hmac.Equal is constant-time, preventing timing side channels.
		if !hmac.Equal(sig, mac.Sum(nil)) {
			return ErrInvalidSignature
		}
		return nil
	case RS256:
		sum := sha256.Sum256(signingInput)
		if err := rsa.VerifyPKCS1v15(v.rsaPub, crypto.SHA256, sum[:], sig); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidSignature, err)
		}
		return nil
	default:
		return fmt.Errorf("auth: unsupported signing method %q", v.method)
	}
}
