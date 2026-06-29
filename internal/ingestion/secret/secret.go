// Package secret implements the Secret Scanner (COMP-011, ADR-0014) — the
// pre-chunk gate of the ProcessFile stage that prevents any secret value from
// reaching a chunk or an external embedding/LLM call (INV-008, NFR-005, FR-018).
//
// The scanner is gitleaks-style: a curated ruleset of named secret patterns, a
// Shannon-entropy fallback for high-entropy assignments, and an always-skip list
// of extensions (.env, certificate/key files) that are excluded wholesale. A hit
// yields a Finding carrying only the secret_type and the matched file — never the
// secret value (the value is deliberately not stored on the Finding so it cannot
// leak into an event payload, a log, or a chunk).
//
// ADR-0014 selects an "established library"; this card ships a self-contained
// gitleaks-style ruleset to avoid adding a heavyweight third-party dependency to
// the module while preserving the same detection contract. The ruleset is the
// single point to extend as new credential formats emerge (see Worktree notes).
package secret

import (
	"math"
	"path"
	"regexp"
	"strings"
)

// Type is the secret_type label carried on SecretDetected (EVT-010). The set is
// constrained to the values in domain/events.yml.
type Type string

const (
	TypeAPIKey      Type = "api_key"
	TypePrivateKey  Type = "private_key"
	TypePassword    Type = "password"
	TypeToken       Type = "token"
	TypeCertificate Type = "certificate"
	TypeEnvFile     Type = "env_file"
)

// Finding is the result of a positive detection. It NEVER carries the secret
// value — only the classification and the rule that matched. This is the
// structural guarantee behind INV-008: there is no field through which a secret
// value could escape the scanner.
type Finding struct {
	Type Type
	Rule string
}

// rule is one named pattern in the curated ruleset.
type rule struct {
	name    string
	typ     Type
	pattern *regexp.Regexp
}

// alwaysSkipExt maps an always-excluded file extension to its secret_type. These
// files are excluded wholesale regardless of content (AC-053): an .env or a
// certificate/key file is assumed to carry secrets.
var alwaysSkipExt = map[string]Type{
	".env":      TypeEnvFile,
	".pem":      TypeCertificate,
	".key":      TypePrivateKey,
	".crt":      TypeCertificate,
	".cer":      TypeCertificate,
	".der":      TypeCertificate,
	".p12":      TypeCertificate,
	".pfx":      TypeCertificate,
	".keystore": TypeCertificate,
	".jks":      TypeCertificate,
}

// alwaysSkipBase matches dotenv variants by basename (e.g. .env.local,
// .env.production).
var alwaysSkipBase = regexp.MustCompile(`^\.env(\..+)?$`)

// rules is the curated, ordered detection ruleset. Named patterns first; the
// entropy heuristic in Scan is the defence-in-depth fallback.
var rules = []rule{
	{"aws-access-key-id", TypeAPIKey, regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA|ANPA|ANVA)[0-9A-Z]{16}\b`)},
	{"github-token", TypeToken, regexp.MustCompile(`\bgh[pousr]_[0-9A-Za-z]{36,255}\b`)},
	{"github-pat-fine-grained", TypeToken, regexp.MustCompile(`\bgithub_pat_[0-9A-Za-z_]{22,255}\b`)},
	{"gitlab-pat", TypeToken, regexp.MustCompile(`\bglpat-[0-9A-Za-z\-_]{20,}\b`)},
	{"slack-token", TypeToken, regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`)},
	{"google-api-key", TypeAPIKey, regexp.MustCompile(`\bAIza[0-9A-Za-z\-_]{35}\b`)},
	{"stripe-secret-key", TypeAPIKey, regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[0-9A-Za-z]{16,}\b`)},
	{"openai-key", TypeAPIKey, regexp.MustCompile(`\bsk-[A-Za-z0-9]{20}T3BlbkFJ[A-Za-z0-9]{20}\b`)},
	{"private-key-block", TypePrivateKey, regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP )?PRIVATE KEY-----`)},
	{"certificate-block", TypeCertificate, regexp.MustCompile(`-----BEGIN CERTIFICATE-----`)},
	{"jwt", TypeToken, regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)},
	{"basic-auth-url", TypePassword, regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]+:[^/\s:@]{3,}@`)},
}

// assignmentRe matches "secret-ish" key/value assignments whose value is then
// entropy-tested. Keys such as password, secret, token, api_key, access_key.
var assignmentRe = regexp.MustCompile(`(?i)\b(pass(?:word|wd)?|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|client[_-]?secret|auth)\b\s*[:=]\s*["']?([^\s"';,}]{12,})["']?`)

// Scanner detects secrets in a file's content. It is safe for concurrent use and
// holds no per-file state.
type Scanner struct {
	// entropyThreshold is the Shannon-entropy (bits/char) cutoff above which an
	// assignment value is treated as a probable secret. ~4.0 catches base64/hex
	// key material while tolerating ordinary identifiers and prose.
	entropyThreshold float64
}

// New returns a Scanner with production defaults.
func New() *Scanner {
	return &Scanner{entropyThreshold: 4.0}
}

// NewWithEntropy returns a Scanner with a custom entropy threshold (tests).
func NewWithEntropy(threshold float64) *Scanner {
	return &Scanner{entropyThreshold: threshold}
}

// ScanPath reports whether a file must be excluded purely on its path/extension
// (the always-skip list), without reading content. Returns the type and true on
// a match. Used so .env / certificate files are excluded even if unreadable.
func (s *Scanner) ScanPath(filePath string) (Finding, bool) {
	base := strings.ToLower(path.Base(filePath))
	if alwaysSkipBase.MatchString(base) {
		return Finding{Type: TypeEnvFile, Rule: "always-skip:dotenv"}, true
	}
	if typ, ok := alwaysSkipExt[strings.ToLower(path.Ext(base))]; ok {
		return Finding{Type: typ, Rule: "always-skip:extension"}, true
	}
	return Finding{}, false
}

// Scan runs the full gate: always-skip path rules, named patterns, then the
// entropy fallback. It returns the first Finding (type + rule, never the value)
// and true if the file must be excluded.
func (s *Scanner) Scan(filePath string, content []byte) (Finding, bool) {
	if f, ok := s.ScanPath(filePath); ok {
		return f, true
	}

	text := string(content)
	for _, r := range rules {
		if r.pattern.MatchString(text) {
			return Finding{Type: r.typ, Rule: r.name}, true
		}
	}

	// Entropy fallback: a high-entropy value assigned to a secret-ish key is a
	// probable credential not covered by a named pattern (defence-in-depth).
	for _, m := range assignmentRe.FindAllStringSubmatch(text, -1) {
		value := m[2]
		if shannonEntropy(value) >= s.entropyThreshold {
			return Finding{Type: classifyKey(m[1]), Rule: "high-entropy-assignment"}, true
		}
	}
	return Finding{}, false
}

// classifyKey maps a matched assignment key to a secret_type.
func classifyKey(key string) Type {
	k := strings.ToLower(key)
	switch {
	case strings.Contains(k, "pass"):
		return TypePassword
	case strings.Contains(k, "private"):
		return TypePrivateKey
	case strings.Contains(k, "token"):
		return TypeToken
	case strings.Contains(k, "key"):
		return TypeAPIKey
	default:
		return TypeToken
	}
}

// shannonEntropy returns the Shannon entropy of s in bits per character.
func shannonEntropy(s string) float64 {
	if s == "" {
		return 0
	}
	var freq [256]float64
	var total float64
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
		total++
	}
	var h float64
	for _, c := range freq {
		if c == 0 {
			continue
		}
		p := c / total
		h -= p * math.Log2(p)
	}
	return h
}
