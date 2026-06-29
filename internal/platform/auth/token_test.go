package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"strings"
	"testing"
	"time"
)

// fixedClock returns a deterministic now() for reproducible expiry tests.
func fixedClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func validClaims() Claims {
	return Claims{
		UserID:         "user-1",
		ProjectID:      "proj-1",
		OrganizationID: "org-1",
		Role:           RoleMember,
	}
}

func newHSPair(t *testing.T, now time.Time) (*Issuer, *Verifier) {
	t.Helper()
	secret := []byte("top-secret-key-for-tests")
	iss, err := NewIssuer(IssuerConfig{
		Method: HS256, HMACSecret: secret, Issuer: "codeatlas", TTL: time.Hour, Now: fixedClock(now),
	})
	if err != nil {
		t.Fatalf("NewIssuer: %v", err)
	}
	ver, err := NewVerifier(VerifierConfig{
		Method: HS256, HMACSecret: secret, Issuer: "codeatlas", Leeway: 30 * time.Second, Now: fixedClock(now),
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	return iss, ver
}

func TestIssueVerify_RoundTrip_HS256(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	iss, ver := newHSPair(t, now)

	token, err := iss.Issue(validClaims())
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	got, err := ver.Verify(token)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if got.UserID != "user-1" || got.ProjectID != "proj-1" || got.OrganizationID != "org-1" || got.Role != RoleMember {
		t.Fatalf("claims round-trip mismatch: %+v", got)
	}
	if got.Issuer != "codeatlas" {
		t.Errorf("issuer = %q, want codeatlas", got.Issuer)
	}
	if !got.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Errorf("exp = %v, want %v", got.ExpiresAt, now.Add(time.Hour))
	}
}

func TestIssueVerify_RoundTrip_RS256(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	iss, err := NewIssuer(IssuerConfig{Method: RS256, RSAPrivateKey: key, Issuer: "codeatlas", TTL: time.Hour, Now: fixedClock(now)})
	if err != nil {
		t.Fatalf("NewIssuer: %v", err)
	}
	ver, err := NewVerifier(VerifierConfig{Method: RS256, RSAPublicKey: &key.PublicKey, Issuer: "codeatlas", Now: fixedClock(now)})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	token, err := iss.Issue(validClaims())
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	got, err := ver.Verify(token)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if got.UserID != "user-1" || got.Role != RoleMember {
		t.Fatalf("claims mismatch: %+v", got)
	}
}

func TestVerify_Expired(t *testing.T) {
	issueTime := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	iss, _ := newHSPair(t, issueTime)
	token, err := iss.Issue(validClaims())
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	// Verify two hours later — well beyond the 1h TTL + 30s leeway.
	_, ver := newHSPair(t, issueTime.Add(2*time.Hour))
	_, err = ver.Verify(token)
	if !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("Verify expired: got %v, want ErrTokenExpired", err)
	}
}

func TestVerify_WithinLeeway(t *testing.T) {
	issueTime := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	iss, _ := newHSPair(t, issueTime)
	token, _ := iss.Issue(validClaims())
	// 10s past expiry but inside the 30s leeway: must still verify.
	_, ver := newHSPair(t, issueTime.Add(time.Hour+10*time.Second))
	if _, err := ver.Verify(token); err != nil {
		t.Fatalf("Verify within leeway: %v", err)
	}
}

func TestVerify_Tampered(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	iss, ver := newHSPair(t, now)
	token, _ := iss.Issue(validClaims())

	parts := strings.Split(token, ".")
	// Flip a character in the payload segment, keeping it valid base64url.
	payload := []byte(parts[1])
	if payload[0] == 'A' {
		payload[0] = 'B'
	} else {
		payload[0] = 'A'
	}
	tampered := parts[0] + "." + string(payload) + "." + parts[2]
	if _, err := ver.Verify(tampered); !errors.Is(err, ErrInvalidSignature) && !errors.Is(err, ErrMalformedToken) {
		t.Fatalf("Verify tampered: got %v, want signature/malformed error", err)
	}
}

func TestVerify_WrongSignature(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	iss, _ := newHSPair(t, now)
	token, _ := iss.Issue(validClaims())

	// Verifier with a different secret must reject the signature.
	other, err := NewVerifier(VerifierConfig{Method: HS256, HMACSecret: []byte("a-completely-different-secret"), Issuer: "codeatlas", Now: fixedClock(now)})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	if _, err := other.Verify(token); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("Verify wrong secret: got %v, want ErrInvalidSignature", err)
	}
}

func TestVerify_AlgConfusion_None(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	_, ver := newHSPair(t, now)
	// header {"alg":"none","typ":"JWT"} with no signature.
	header := b64.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload := b64.EncodeToString([]byte(`{"sub":"x","org_id":"o","role":"owner","exp":9999999999}`))
	forged := header + "." + payload + "."
	if _, err := ver.Verify(forged); !errors.Is(err, ErrUnexpectedAlg) {
		t.Fatalf("Verify alg=none: got %v, want ErrUnexpectedAlg", err)
	}
}

func TestVerify_AlgConfusion_RSAKeyAsHMAC(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	// Verifier configured for RS256; attacker submits an HS256 token. The alg pin
	// must reject it before any key misuse.
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	ver, err := NewVerifier(VerifierConfig{Method: RS256, RSAPublicKey: &key.PublicKey, Issuer: "codeatlas", Now: fixedClock(now)})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	hsIss, _ := newHSPair(t, now)
	hsToken, _ := hsIss.Issue(validClaims())
	if _, err := ver.Verify(hsToken); !errors.Is(err, ErrUnexpectedAlg) {
		t.Fatalf("Verify HS token on RS verifier: got %v, want ErrUnexpectedAlg", err)
	}
}

func TestVerify_WrongIssuer(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	secret := []byte("shared-secret-value")
	iss, _ := NewIssuer(IssuerConfig{Method: HS256, HMACSecret: secret, Issuer: "evil", TTL: time.Hour, Now: fixedClock(now)})
	ver, _ := NewVerifier(VerifierConfig{Method: HS256, HMACSecret: secret, Issuer: "codeatlas", Now: fixedClock(now)})
	token, _ := iss.Issue(validClaims())
	if _, err := ver.Verify(token); !errors.Is(err, ErrInvalidIssuer) {
		t.Fatalf("Verify wrong issuer: got %v, want ErrInvalidIssuer", err)
	}
}

func TestVerify_Malformed(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	_, ver := newHSPair(t, now)
	for _, tok := range []string{"", "a.b", "not-a-token", "a.b.c.d", "@.@.@"} {
		if _, err := ver.Verify(tok); !errors.Is(err, ErrMalformedToken) && !errors.Is(err, ErrInvalidSignature) {
			t.Errorf("Verify(%q): got %v, want malformed/invalid", tok, err)
		}
	}
}

func TestIssue_MissingClaims(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	iss, _ := newHSPair(t, now)
	tests := []struct {
		name   string
		claims Claims
	}{
		{"no sub", Claims{OrganizationID: "o", Role: RoleMember}},
		{"no org", Claims{UserID: "u", Role: RoleMember}},
		{"bad role", Claims{UserID: "u", OrganizationID: "o", Role: Role("admin")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := iss.Issue(tt.claims); !errors.Is(err, ErrInvalidClaims) {
				t.Fatalf("Issue: got %v, want ErrInvalidClaims", err)
			}
		})
	}
}

func TestVerify_MissingClaim_Rejected(t *testing.T) {
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	secret := []byte("shared-secret-value")
	iss, _ := NewIssuer(IssuerConfig{Method: HS256, HMACSecret: secret, Issuer: "codeatlas", TTL: time.Hour, Now: fixedClock(now)})
	ver, _ := NewVerifier(VerifierConfig{Method: HS256, HMACSecret: secret, Issuer: "codeatlas", Now: fixedClock(now)})

	// Build a correctly-signed token whose payload omits org_id, simulating a
	// token from a buggy/old issuer. The verifier must still reject it.
	header := b64.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := b64.EncodeToString([]byte(`{"iss":"codeatlas","sub":"u","role":"owner","exp":9999999999}`))
	signingInput := header + "." + payload
	sig, _ := iss.sign([]byte(signingInput))
	token := signingInput + "." + b64.EncodeToString(sig)

	if _, err := ver.Verify(token); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("Verify missing org_id: got %v, want ErrInvalidClaims", err)
	}
}

func TestNewIssuerVerifier_ConfigErrors(t *testing.T) {
	if _, err := NewIssuer(IssuerConfig{Method: HS256, TTL: time.Hour}); err == nil {
		t.Error("NewIssuer HS256 without secret: want error")
	}
	if _, err := NewIssuer(IssuerConfig{Method: HS256, HMACSecret: []byte("x")}); err == nil {
		t.Error("NewIssuer zero TTL: want error")
	}
	if _, err := NewIssuer(IssuerConfig{Method: "ES256", HMACSecret: []byte("x"), TTL: time.Hour}); err == nil {
		t.Error("NewIssuer unsupported method: want error")
	}
	if _, err := NewVerifier(VerifierConfig{Method: RS256}); err == nil {
		t.Error("NewVerifier RS256 without key: want error")
	}
	if _, err := NewVerifier(VerifierConfig{Method: HS256, HMACSecret: []byte("x"), Leeway: -time.Second}); err == nil {
		t.Error("NewVerifier negative leeway: want error")
	}
}
