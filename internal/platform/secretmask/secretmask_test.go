package secretmask

import (
	"strings"
	"testing"
)

func TestMask_RedactsNamedSecrets(t *testing.T) {
	tests := []struct {
		name   string
		secret string
		want   Kind
	}{
		{"aws-access-key", "AKIAIOSFODNN7EXAMPLE", KindAPIKey},
		{"github-token", "ghp_" + strings.Repeat("a", 36), KindToken},
		{"stripe-key", "sk_live_" + strings.Repeat("b", 24), KindAPIKey},
		{"private-key", "-----BEGIN RSA PRIVATE KEY-----", KindPrivateKey},
		{"certificate", "-----BEGIN CERTIFICATE-----", KindCertificate},
	}
	m := New()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := "const cfg = \"" + tc.secret + "\""
			out, findings := m.Mask(in)
			if strings.Contains(out, tc.secret) {
				t.Fatalf("masked output still contains the secret value: %q", out)
			}
			if len(findings) == 0 {
				t.Fatalf("expected at least one finding")
			}
			if findings[0].Kind != tc.want {
				t.Fatalf("kind = %q, want %q", findings[0].Kind, tc.want)
			}
		})
	}
}

// TestMask_RedactsBasicAuthURL covers the ingestion-parity basic-auth-url rule
// (ADR-0017/NFR-005): the user:password segment of a credentialed URL is redacted
// before send, while the scheme and host remain so the prompt stays readable.
func TestMask_RedactsBasicAuthURL(t *testing.T) {
	m := New()
	in := "clone via https://user:s3cr3t@host/x and retry"
	out, findings := m.Mask(in)
	if strings.Contains(out, "s3cr3t") {
		t.Fatalf("basic-auth password not redacted: %q", out)
	}
	if strings.Contains(out, "user:s3cr3t") {
		t.Fatalf("credential segment leaked: %q", out)
	}
	if !strings.Contains(out, "https://") || !strings.Contains(out, "@host/x") {
		t.Fatalf("scheme/host should be preserved: %q", out)
	}
	if len(findings) == 0 || findings[0].Kind != KindPassword {
		t.Fatalf("expected a password finding, got %+v", findings)
	}
}

// TestMask_RedactsCertificateBlock covers the ingestion-parity certificate-block
// rule and the NFR-005 whole-body fix: the PEM marker AND every base64 body line of
// a certificate are redacted at query time, not just the BEGIN header.
func TestMask_RedactsCertificateBlock(t *testing.T) {
	m := New()
	body := "MIIB1jCCAX2gAwIBAgIUABCDEFGHIJ1234567890abcdefKLMNOPQR"
	in := "cert = \"-----BEGIN CERTIFICATE-----\n" + body + "\n-----END CERTIFICATE-----\""
	out, findings := m.Mask(in)
	if strings.Contains(out, "-----BEGIN CERTIFICATE-----") {
		t.Fatalf("certificate marker not redacted: %q", out)
	}
	if strings.Contains(out, body) {
		t.Fatalf("certificate body leaked: %q", out)
	}
	if len(findings) == 0 || findings[0].Kind != KindCertificate {
		t.Fatalf("expected a certificate finding, got %+v", findings)
	}
}

// TestMask_RedactsPrivateKeyBlockBody covers the CRITICAL NFR-005 fix: the WHOLE
// PEM private-key block — the BEGIN/END markers AND every base64 body line — is
// redacted, so no key material is forwarded to EXT-002. The previous header-only
// rule left the `MIIEvQ...` body verbatim.
func TestMask_RedactsPrivateKeyBlockBody(t *testing.T) {
	m := New()
	bodyLine1 := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQ"
	bodyLine2 := "C2KbleAKmHJDEVELOPMENTONLYbodylineTWOabcdefghij1234"
	in := "key := \"-----BEGIN PRIVATE KEY-----\n" + bodyLine1 + "\n" + bodyLine2 + "\n-----END PRIVATE KEY-----\""
	out, findings := m.Mask(in)
	if !strings.Contains(out, "[REDACTED:private_key]") {
		t.Fatalf("expected private-key redaction token: %q", out)
	}
	if strings.Contains(out, bodyLine1) || strings.Contains(out, bodyLine2) {
		t.Fatalf("private-key body leaked: %q", out)
	}
	if strings.Contains(out, "BEGIN PRIVATE KEY") || strings.Contains(out, "END PRIVATE KEY") {
		t.Fatalf("PEM markers leaked: %q", out)
	}
	if len(findings) == 0 || findings[0].Kind != KindPrivateKey {
		t.Fatalf("expected a private_key finding, got %+v", findings)
	}
}

// TestMask_RedactsTruncatedPrivateKey covers the fail-safe: a BEGIN marker with NO
// matching END (a key cut at a chunk boundary) is still fully redacted to
// end-of-input, so a partial key body cannot slip through.
func TestMask_RedactsTruncatedPrivateKey(t *testing.T) {
	m := New()
	bodyLine1 := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQ"
	bodyLine2 := "TRUNCATEDbodylineNoEndMarkerABCDEFGHIJKLMNOPqrstuv"
	in := "-----BEGIN RSA PRIVATE KEY-----\n" + bodyLine1 + "\n" + bodyLine2
	out, findings := m.Mask(in)
	if strings.Contains(out, bodyLine1) || strings.Contains(out, bodyLine2) {
		t.Fatalf("truncated private-key body leaked: %q", out)
	}
	if !strings.Contains(out, "[REDACTED:private_key]") {
		t.Fatalf("expected private-key redaction token: %q", out)
	}
	if len(findings) == 0 || findings[0].Kind != KindPrivateKey {
		t.Fatalf("expected a private_key finding, got %+v", findings)
	}
}

// TestMask_RedactsTokenOnlyURLUserinfo covers the bare-userinfo gap: an opaque
// token carried in the URL userinfo (scheme://token@host, no user:pass colon) is
// redacted, while the scheme and host remain so the prompt stays readable.
func TestMask_RedactsTokenOnlyURLUserinfo(t *testing.T) {
	m := New()
	in := "git remote add origin https://ghp_xxxOPAQUEtoken@github.com/acme/repo.git"
	out, findings := m.Mask(in)
	if strings.Contains(out, "ghp_xxxOPAQUEtoken") {
		t.Fatalf("token-only userinfo not redacted: %q", out)
	}
	if !strings.Contains(out, "https://") || !strings.Contains(out, "@github.com/acme/repo.git") {
		t.Fatalf("scheme/host should be preserved: %q", out)
	}
	if len(findings) == 0 {
		t.Fatalf("expected a finding for the token-only userinfo")
	}
}

func TestMask_RedactsHighEntropyAssignment(t *testing.T) {
	m := New()
	secret := "Zx9Qw3Rt7Yu1Pl4Kj8Hg2Fd6Sa0Mn5Bv"
	in := "password = \"" + secret + "\""
	out, findings := m.Mask(in)
	if strings.Contains(out, secret) {
		t.Fatalf("high-entropy value not redacted: %q", out)
	}
	if len(findings) == 0 || findings[0].Kind != KindPassword {
		t.Fatalf("expected a password finding, got %+v", findings)
	}
	// The key is preserved so the prompt stays readable.
	if !strings.Contains(out, "password") {
		t.Fatalf("assignment key should be preserved: %q", out)
	}
}

func TestMask_LeavesOrdinaryCodeUnchanged(t *testing.T) {
	m := New()
	in := "func Authenticate(token string) error { return validate(token) }"
	out, findings := m.Mask(in)
	if out != in {
		t.Fatalf("ordinary code was altered: %q", out)
	}
	if len(findings) != 0 {
		t.Fatalf("expected no findings, got %+v", findings)
	}
}

func TestMask_RedactsMultipleOccurrences(t *testing.T) {
	m := New()
	a := "AKIAIOSFODNN7EXAMPLE"
	b := "AKIA1234567890ABCDEF"
	in := a + " and " + b
	out, findings := m.Mask(in)
	if strings.Contains(out, a) || strings.Contains(out, b) {
		t.Fatalf("not all occurrences redacted: %q", out)
	}
	if len(findings) != 2 {
		t.Fatalf("expected 2 findings, got %d", len(findings))
	}
}
