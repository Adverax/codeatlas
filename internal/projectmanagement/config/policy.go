// Package config is the Project Configuration Service (COMP-004) of CTX-001. It
// holds per-project exclusion rules (FR-002) and the LLM data policy (FR-020).
//
// This card stores and validates the policy; enforcement at the LLM call site is
// the responsibility of CTX-003 / CARD-011 (AC-058). Exclusion rules are
// validated for syntactic correctness here; the actual file skipping happens in
// the Ingestion context (CTX-002) on the next IngestionJob.
package config

import (
	"errors"
	"strings"
)

// LLMDataPolicy is the per-project data-handling policy for external LLM calls
// (FR-020). The three values are stable for MVP.
type LLMDataPolicy string

const (
	// PolicyAllowExternalLLM permits sending project data to an external LLM.
	PolicyAllowExternalLLM LLMDataPolicy = "allow_external_llm"
	// PolicyDenyExternalLLM blocks all external LLM calls (AC-058, enforced by CTX-003).
	PolicyDenyExternalLLM LLMDataPolicy = "deny_external_llm"
	// PolicyMaskSensitiveData masks sensitive data before sending to the LLM.
	PolicyMaskSensitiveData LLMDataPolicy = "mask_sensitive_data"
)

// DefaultLLMDataPolicy is the policy a project gets at creation time.
const DefaultLLMDataPolicy = PolicyAllowExternalLLM

// ErrInvalidPolicyValue is returned for an unknown policy value (AC-059).
var ErrInvalidPolicyValue = errors.New("config: invalid llm data policy value")

// Valid reports whether p is one of the known policy values.
func (p LLMDataPolicy) Valid() bool {
	switch p {
	case PolicyAllowExternalLLM, PolicyDenyExternalLLM, PolicyMaskSensitiveData:
		return true
	default:
		return false
	}
}

// ParseLLMDataPolicy validates and returns a policy value (AC-059).
func ParseLLMDataPolicy(s string) (LLMDataPolicy, error) {
	p := LLMDataPolicy(strings.TrimSpace(s))
	if !p.Valid() {
		return "", ErrInvalidPolicyValue
	}
	return p, nil
}

// AllowsExternalLLM reports whether external LLM calls are permitted under p.
// CTX-003 (CARD-011) consults this at the LLM call site (AC-058).
func (p LLMDataPolicy) AllowsExternalLLM() bool {
	return p != PolicyDenyExternalLLM
}
