package generation

import "context"

// DataPolicy is the per-project LLM data policy as the generation ACL sees it
// (FR-020). It is a context-local enum so this package does not import the CTX-001
// projectmanagement context (NFR-007); the app wiring adapts CTX-001's stored
// policy value into one of these.
type DataPolicy string

const (
	// PolicyAllow permits sending the assembled prompt to EXT-002 unmodified.
	PolicyAllow DataPolicy = "allow"
	// PolicyDeny blocks all external LLM calls: the ACL short-circuits before any
	// EXT-002 call (ADR-0017, AC-058).
	PolicyDeny DataPolicy = "deny"
	// PolicyMask redacts sensitive values from the assembled prompt before the
	// EXT-002 call (ADR-0017).
	PolicyMask DataPolicy = "mask"
)

// PolicyProvider resolves the LLM data policy for a project. The app/server wires
// an adapter over the CTX-001 project store (which owns FR-020). A nil provider is
// treated as PolicyAllow (the project default).
type PolicyProvider interface {
	LLMDataPolicy(ctx context.Context, projectID string) (DataPolicy, error)
}

// PolicyDeniedError is returned when the project's policy forbids external LLM
// calls. No EXT-002 call is made. The HTTP boundary maps it to 503
// llm_policy_denied.
type PolicyDeniedError struct {
	ProjectID string
}

func (e *PolicyDeniedError) Error() string {
	return "generation: external LLM calls denied by project data policy"
}

// staticPolicy is the default PolicyProvider used when none is wired: every project
// resolves to PolicyAllow.
type staticPolicy struct{ p DataPolicy }

func (s staticPolicy) LLMDataPolicy(context.Context, string) (DataPolicy, error) { return s.p, nil }
