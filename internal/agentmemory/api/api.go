// Package api defines the Memory Retrieval API (COMP-025) of the CTX-004 Agent
// Memory bounded context — the published, in-process port that CTX-003 (Retrieval
// & Generation) consumes before context assembly (ADR-0008, FR-022). CTX-003
// queries a project's memory by type and/or keyword and prepends the results as a
// "Known facts" section so the LLM has stable background knowledge.
//
// This package is the contract, not the implementation: it declares the
// RetrievalPort interface and its query/result value types in terms of the domain
// aggregate. The pgx adapter that satisfies it lives in
// internal/agentmemory/store. CTX-003 depends on this port only — never on the
// store internals (NFR-007). This package imports no other bounded context.
package api

import (
	"context"

	"github.com/adverax/codeatlas/internal/agentmemory/memory"
)

// DefaultLimit caps how many memory entries a query returns when the caller does
// not specify a limit, keeping the prepended "Known facts" section bounded.
const DefaultLimit = 20

// Query selects a project's memory entries for retrieval. ProjectID is required;
// Types and Keyword are optional narrowing filters.
type Query struct {
	// ProjectID scopes the lookup to one project (required, FR-019).
	ProjectID string
	// Types filters by memory_type; empty matches all types.
	Types []memory.MemoryType
	// Keyword is an optional case-insensitive substring match on content (a
	// keyword fallback; semantic ranking is a post-MVP enhancement of the adapter).
	Keyword string
	// Limit caps the number of returned entries; <=0 uses DefaultLimit.
	Limit int
}

// EffectiveLimit returns the query limit, applying DefaultLimit when unset.
func (q Query) EffectiveLimit() int {
	if q.Limit <= 0 {
		return DefaultLimit
	}
	return q.Limit
}

// TypeStrings returns the query's memory types as raw strings for the adapter.
func (q Query) TypeStrings() []string {
	if len(q.Types) == 0 {
		return nil
	}
	out := make([]string, len(q.Types))
	for i, t := range q.Types {
		out[i] = string(t)
	}
	return out
}

// RetrievalPort is the port CTX-003 consumes to fetch a project's stable memory
// before assembling the LLM context. Implementations return entries ordered by
// recency (most recently confirmed first); an empty project yields an empty,
// non-nil slice and a nil error.
type RetrievalPort interface {
	QueryMemories(ctx context.Context, q Query) ([]memory.Entry, error)
}
