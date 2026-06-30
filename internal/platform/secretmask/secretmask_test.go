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
