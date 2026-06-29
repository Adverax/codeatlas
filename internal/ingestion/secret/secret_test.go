package secret_test

import (
	"strings"
	"testing"

	"github.com/adverax/codeatlas/internal/ingestion/secret"
)

// TestSecretDetection_AWSKeyTriggerSkipAndWarning covers AC-051: a hard-coded AWS
// key is detected as an api_key and the file is excluded; the Finding never
// carries the secret value.
func TestSecretDetection_AWSKeyTriggerSkipAndWarning(t *testing.T) {
	s := secret.New()
	content := []byte(`const awsKey = "AKIAIOSFODNN7EXAMPLE"`)

	f, hit := s.Scan("config/app.go", content)
	if !hit {
		t.Fatal("expected AWS key to be detected")
	}
	if f.Type != secret.TypeAPIKey {
		t.Errorf("secret_type = %q, want %q", f.Type, secret.TypeAPIKey)
	}
	// The Finding has only Type and Rule — there is structurally no field that
	// could carry the secret value (INV-008).
	if strings.Contains(f.Rule, "AKIA") {
		t.Errorf("rule label leaked secret material: %q", f.Rule)
	}
}

// TestSecretDetection_NoFalsePositiveOnCleanFile covers AC-052: ordinary business
// logic with no secrets is not flagged.
func TestSecretDetection_NoFalsePositiveOnCleanFile(t *testing.T) {
	s := secret.New()
	clean := []byte(`package billing

// CalculateTotal sums line items and applies tax.
func CalculateTotal(items []LineItem, taxRate float64) float64 {
	var total float64
	for _, it := range items {
		total += it.Price * float64(it.Quantity)
	}
	return total * (1 + taxRate)
}
`)
	if f, hit := s.Scan("billing/total.go", clean); hit {
		t.Errorf("clean file flagged as secret: %+v", f)
	}
}

// TestSecretDetection_EnvFileAlwaysExcluded covers AC-053: a .env file is excluded
// wholesale as env_file regardless of content.
func TestSecretDetection_EnvFileAlwaysExcluded(t *testing.T) {
	s := secret.New()
	env := []byte("DATABASE_URL=postgres://u:p@h/db\nAPI_SECRET=shhh\n")

	f, hit := s.Scan(".env", env)
	if !hit {
		t.Fatal("expected .env to be excluded")
	}
	if f.Type != secret.TypeEnvFile {
		t.Errorf("secret_type = %q, want %q", f.Type, secret.TypeEnvFile)
	}

	// Variants and path-only detection.
	for _, p := range []string{".env.local", "config/.env.production", "service/private.pem", "tls/server.key"} {
		if _, hit := s.ScanPath(p); !hit {
			t.Errorf("ScanPath(%q) = not excluded, want excluded", p)
		}
	}
}

// TestSecretDetection_DetectsEachSecretType proves every secret_type label is
// reachable and that the value is never echoed in the Finding (NFR-005).
func TestSecretDetection_DetectsEachSecretType(t *testing.T) {
	s := secret.New()
	tests := []struct {
		name    string
		path    string
		content string
		want    secret.Type
	}{
		{"aws", "a.go", `key = "AKIAIOSFODNN7EXAMPLE"`, secret.TypeAPIKey},
		{"github-token", "b.go", `tok := "ghp_` + strings.Repeat("a", 36) + `"`, secret.TypeToken},
		{"private-key", "c.txt", "-----BEGIN RSA PRIVATE KEY-----\nMIIE...", secret.TypePrivateKey},
		{"certificate", "d.txt", "-----BEGIN CERTIFICATE-----\nMIID...", secret.TypeCertificate},
		{"password-url", "e.go", `db := "postgres://user:supersecret@host/db"`, secret.TypePassword},
		{"env-by-path", ".env", "X=1", secret.TypeEnvFile},
		{"high-entropy-token", "f.yaml", `api_key: "Zx9Kdje93kdLLpq82MfQ72bdYt1aZc0w"`, secret.TypeAPIKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, hit := s.Scan(tt.path, []byte(tt.content))
			if !hit {
				t.Fatalf("expected detection for %s", tt.name)
			}
			if f.Type != tt.want {
				t.Errorf("type = %q, want %q", f.Type, tt.want)
			}
		})
	}
}
