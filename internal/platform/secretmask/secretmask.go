// Package secretmask is the shared, query-time sensitive-data masker (ADR-0017).
//
// It lives in the platform shared kernel so any bounded context can reuse a single
// definition of "what is sensitive" without crossing a context boundary (NFR-007).
// CTX-003 generation uses it to redact secrets from an assembled LLM prompt before
// the EXT-002 call when the project's LLM data policy is mask_sensitive_data; the
// deny_external_llm policy short-circuits before masking runs (ADR-0017, AC-058).
//
// Unlike the ingestion-time Secret Scanner (ADR-0014), which excludes whole files
// and deliberately never exposes the matched value, query-time masking must locate
// and replace the offending substrings in place. This package therefore owns its
// own redacting ruleset (the same gitleaks-style named patterns plus a
// high-entropy assignment fallback) and returns the redacted text. The matched
// secret value is replaced with an opaque placeholder and is never returned to the
// caller, logged, or otherwise retained.
package secretmask

import (
	"math"
	"regexp"
	"strings"
)

// Kind classifies a redaction so callers can report what category of secret was
// masked without ever seeing the value.
type Kind string

const (
	KindAPIKey     Kind = "api_key"
	KindPrivateKey Kind = "private_key"
	KindPassword   Kind = "password"
	KindToken      Kind = "token"
	KindSecret     Kind = "secret"
)

// Finding records a single redaction: only the classification, never the value.
type Finding struct {
	Kind Kind
}

// rule is one named redacting pattern.
type rule struct {
	kind    Kind
	pattern *regexp.Regexp
}

// rules mirrors the ingestion ADR-0014 named ruleset (the single source of truth
// for credential formats) so what is excluded at ingest is redacted at query time.
var rules = []rule{
	{KindAPIKey, regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA|ANPA|ANVA)[0-9A-Z]{16}\b`)},
	{KindToken, regexp.MustCompile(`\bgh[pousr]_[0-9A-Za-z]{36,255}\b`)},
	{KindToken, regexp.MustCompile(`\bgithub_pat_[0-9A-Za-z_]{22,255}\b`)},
	{KindToken, regexp.MustCompile(`\bglpat-[0-9A-Za-z\-_]{20,}\b`)},
	{KindToken, regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`)},
	{KindAPIKey, regexp.MustCompile(`\bAIza[0-9A-Za-z\-_]{35}\b`)},
	{KindAPIKey, regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[0-9A-Za-z]{16,}\b`)},
	{KindAPIKey, regexp.MustCompile(`\bsk-[A-Za-z0-9]{20}T3BlbkFJ[A-Za-z0-9]{20}\b`)},
	{KindPrivateKey, regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP )?PRIVATE KEY-----`)},
	{KindToken, regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)},
}

// assignmentRe matches a secret-ish key/value assignment whose value is then
// entropy-tested. The value is capture group 2; only that group is redacted so the
// surrounding key (which is useful, non-sensitive context) is preserved.
var assignmentRe = regexp.MustCompile(`(?i)(\b(?:pass(?:word|wd)?|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|client[_-]?secret|auth)\b\s*[:=]\s*["']?)([^\s"';,}]{12,})(["']?)`)

// redaction is the opaque placeholder substituted for a matched secret value. It
// carries the kind so a downstream reader can see a redaction happened, but never
// the value.
func redaction(k Kind) string { return "[REDACTED:" + string(k) + "]" }

// Masker redacts sensitive values from text. It is stateless and safe for
// concurrent use.
type Masker struct {
	// entropyThreshold is the Shannon-entropy (bits/char) cutoff above which an
	// assignment value is treated as a probable secret.
	entropyThreshold float64
}

// New returns a Masker with production defaults (entropy threshold 4.0, matching
// the ingestion scanner).
func New() *Masker { return &Masker{entropyThreshold: 4.0} }

// NewWithEntropy returns a Masker with a custom entropy threshold (tests).
func NewWithEntropy(threshold float64) *Masker { return &Masker{entropyThreshold: threshold} }

// Mask returns text with every detected secret value replaced by an opaque
// placeholder, along with the findings (kinds only). When nothing matches it
// returns the input unchanged and a nil findings slice. The function never returns
// any matched secret value.
func (m *Masker) Mask(text string) (string, []Finding) {
	var findings []Finding
	out := text

	for _, r := range rules {
		out = r.pattern.ReplaceAllStringFunc(out, func(string) string {
			findings = append(findings, Finding{Kind: r.kind})
			return redaction(r.kind)
		})
	}

	// Entropy fallback: redact only the high-entropy value of a secret-ish
	// assignment, preserving the key and quoting so the prompt stays readable.
	out = assignmentRe.ReplaceAllStringFunc(out, func(match string) string {
		sub := assignmentRe.FindStringSubmatch(match)
		if sub == nil {
			return match
		}
		value := sub[2]
		if shannonEntropy(value) < m.entropyThreshold {
			return match
		}
		k := classifyKey(sub[1])
		findings = append(findings, Finding{Kind: k})
		return sub[1] + redaction(k) + sub[3]
	})

	return out, findings
}

// classifyKey maps a matched assignment key to a Kind.
func classifyKey(key string) Kind {
	k := strings.ToLower(key)
	switch {
	case strings.Contains(k, "pass"):
		return KindPassword
	case strings.Contains(k, "private"):
		return KindPrivateKey
	case strings.Contains(k, "token"):
		return KindToken
	case strings.Contains(k, "key"):
		return KindAPIKey
	default:
		return KindSecret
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
