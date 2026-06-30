// Package memory holds the AgentMemory aggregate (AGG-005) of the CTX-004 Agent
// Memory bounded context.
//
// An AgentMemory Entry is a stable, source-confirmed piece of project knowledge —
// a confirmed architecture decision, a business rule, a convention, a glossary
// term, or a known risk — persisted across conversations so the agent need not
// re-derive it from chunks on every question (FR-022). The aggregate is pure
// domain: it imports no infrastructure and enforces its invariants inside the
// constructor:
//
//   - INV-011: an Entry is NEVER persisted without at least one source citation
//     that references an indexed CHUNK. New rejects an entry whose citations are
//     absent or external-only; an ExternalRef is additional provenance only.
//   - INV-012: an Entry must carry a valid memory_type, non-empty content, at
//     least one source citation, and a confidence at or above the persistence
//     threshold. Entries below the confidence threshold are not auto-persisted —
//     the agent must not save arbitrary, low-confidence, or transient reasoning.
//
// The citation cross-check (does the referenced chunk actually exist?) is an
// infrastructure concern performed by the service against the store before New is
// called with the confirmed citation set; the aggregate only guarantees the
// presence of a chunk reference.
package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"
)

// MemoryType classifies an AgentMemory entry by the kind of knowledge it records.
type MemoryType string

const (
	// TypeArchitectureDecision is a confirmed architectural choice (e.g.
	// "PostgreSQL chosen over MongoDB"), typically backed by an ADR chunk.
	TypeArchitectureDecision MemoryType = "architecture_decision"
	// TypeBusinessRule is a confirmed domain rule (e.g. "payments use idempotency
	// keys").
	TypeBusinessRule MemoryType = "business_rule"
	// TypeConvention is a confirmed project convention (naming, layout, style).
	TypeConvention MemoryType = "convention"
	// TypeGlossaryTerm is a confirmed definition of a domain/ubiquitous-language
	// term.
	TypeGlossaryTerm MemoryType = "glossary_term"
	// TypeKnownRisk is a confirmed risk or hazard recorded for future answers.
	TypeKnownRisk MemoryType = "known_risk"
)

// Valid reports whether t is one of the five allowed memory types (INV-012). An
// unknown type is rejected with ErrInvalidMemoryType (AC-068, HTTP 422).
func (t MemoryType) Valid() bool {
	switch t {
	case TypeArchitectureDecision, TypeBusinessRule, TypeConvention,
		TypeGlossaryTerm, TypeKnownRisk:
		return true
	default:
		return false
	}
}

// Confidence is the qualitative certainty attached to an entry. Only entries at
// or above the persistence threshold are auto-persisted (INV-012).
type Confidence string

const (
	// ConfidenceLow marks a weakly-supported entry; below the default threshold,
	// so it is not auto-persisted.
	ConfidenceLow Confidence = "low"
	// ConfidenceMedium marks a reasonably-supported entry.
	ConfidenceMedium Confidence = "medium"
	// ConfidenceHigh marks a strongly-supported, confirmed entry.
	ConfidenceHigh Confidence = "high"
)

// DefaultMinConfidence is the persistence gate: an entry strictly below this
// level is not auto-persisted (INV-012). The default rejects ConfidenceLow.
const DefaultMinConfidence = ConfidenceMedium

// score ranks a confidence for threshold comparison; an unknown value scores 0.
func (c Confidence) score() int {
	switch c {
	case ConfidenceHigh:
		return 3
	case ConfidenceMedium:
		return 2
	case ConfidenceLow:
		return 1
	default:
		return 0
	}
}

// Valid reports whether c is a recognised confidence level.
func (c Confidence) Valid() bool { return c.score() > 0 }

// MeetsThreshold reports whether c is at or above min.
func (c Confidence) MeetsThreshold(min Confidence) bool { return c.score() >= min.score() }

// Domain errors. Each maps to a precise rejection reason so the service can
// translate it to the right transport status (e.g. ErrInvalidMemoryType => 422).
var (
	// ErrProjectRequired is returned when project_id is blank.
	ErrProjectRequired = errors.New("agentmemory: project_id is required")
	// ErrInvalidMemoryType is returned for an unrecognised memory_type (AC-068).
	ErrInvalidMemoryType = errors.New("agentmemory: invalid memory_type")
	// ErrContentRequired is returned when content is blank (INV-012).
	ErrContentRequired = errors.New("agentmemory: content is required")
	// ErrInvalidConfidence is returned for an unrecognised confidence value.
	ErrInvalidConfidence = errors.New("agentmemory: invalid confidence")
	// ErrNoCitation is returned when an entry has no source citation (INV-011,
	// AC-066): an unconfirmed inference is never persisted.
	ErrNoCitation = errors.New("agentmemory: at least one source citation is required (INV-011)")
	// ErrBelowConfidenceThreshold is returned when confidence is below the
	// persistence gate (INV-012): low-confidence reasoning is not auto-persisted.
	ErrBelowConfidenceThreshold = errors.New("agentmemory: confidence below persistence threshold (INV-012)")
)

// SourceCitation references the evidence backing an entry: an indexed chunk
// (ChunkID) or, optionally, an external document (ExternalRef). At least one of
// the two must be present for the citation to count. Stale is set when the
// referenced chunk has been pruned by snapshot retention — the entry is retained
// but the citation no longer points at live content (COMP-026).
type SourceCitation struct {
	ChunkID     string
	ExternalRef string
	Stale       bool
}

// isPresent reports whether the citation references anything at all.
func (c SourceCitation) isPresent() bool {
	return strings.TrimSpace(c.ChunkID) != "" || strings.TrimSpace(c.ExternalRef) != ""
}

// Entry is the AgentMemory aggregate root (AGG-005). It is immutable except for
// citation-staleness transitions; mutating fields would change its identity
// (content_hash / source_key), so a "change" is a new entry.
type Entry struct {
	id          string
	projectID   string
	memType     MemoryType
	content     string
	confidence  Confidence
	citations   []SourceCitation
	contentHash string
	sourceKey   string
	createdAt   time.Time
	updatedAt   time.Time
}

// Params are the inputs to New.
type Params struct {
	// ID is the surrogate identity; when blank the store assigns one on insert.
	ID string
	// ProjectID scopes the entry to a project (required).
	ProjectID string
	// Type is the memory_type (required, must be Valid).
	Type MemoryType
	// Content is the knowledge statement (required, non-blank).
	Content string
	// Confidence is the qualitative certainty (required, must be Valid).
	Confidence Confidence
	// Citations are the confirmed source references; at least one must be present
	// (INV-011). Callers pass only citations whose chunks have been verified to
	// exist (the service filters before calling New).
	Citations []SourceCitation
	// MinConfidence may RAISE the persistence gate above DefaultMinConfidence; a
	// blank or below-default value is clamped to DefaultMinConfidence — the gate is
	// never lowered (INV-012).
	MinConfidence Confidence
	// Now stamps created_at/updated_at; zero uses time.Now (UTC).
	Now time.Time
}

// New constructs and validates an AgentMemory entry, enforcing INV-011 and
// INV-012. It returns a typed error for every rejection reason so the caller can
// map it to the right status. Content is trimmed; the content_hash and source_key
// (the idempotency key, AC-067) are derived from the normalised content and the
// sorted citation chunk ids.
func New(p Params) (Entry, error) {
	if strings.TrimSpace(p.ProjectID) == "" {
		return Entry{}, ErrProjectRequired
	}
	if !p.Type.Valid() {
		return Entry{}, ErrInvalidMemoryType
	}
	content := strings.TrimSpace(p.Content)
	if content == "" {
		return Entry{}, ErrContentRequired
	}
	if !p.Confidence.Valid() {
		return Entry{}, ErrInvalidConfidence
	}

	present := make([]SourceCitation, 0, len(p.Citations))
	hasChunk := false
	for _, c := range p.Citations {
		if c.isPresent() {
			c.ChunkID = strings.TrimSpace(c.ChunkID)
			c.ExternalRef = strings.TrimSpace(c.ExternalRef)
			present = append(present, c)
			if c.ChunkID != "" {
				hasChunk = true
			}
		}
	}
	// INV-011: at least one citation must reference an indexed CHUNK. A citation
	// that carries only an ExternalRef is additional provenance, never sufficient
	// on its own (the service additionally confirms the chunk actually exists).
	if !hasChunk {
		return Entry{}, ErrNoCitation
	}

	// INV-012: a caller may RAISE the persistence gate but never lower it below
	// DefaultMinConfidence. An untrusted caller must not be able to admit
	// low-confidence reasoning by passing a weaker MinConfidence; a blank or
	// below-default value is clamped up to the floor.
	min := p.MinConfidence
	if !min.Valid() || min.score() < DefaultMinConfidence.score() {
		min = DefaultMinConfidence
	}
	if !p.Confidence.MeetsThreshold(min) {
		return Entry{}, ErrBelowConfidenceThreshold
	}

	now := p.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	return Entry{
		id:          p.ID,
		projectID:   strings.TrimSpace(p.ProjectID),
		memType:     p.Type,
		content:     content,
		confidence:  p.Confidence,
		citations:   present,
		contentHash: hashContent(content),
		sourceKey:   sourceKey(present),
		createdAt:   now,
		updatedAt:   now,
	}, nil
}

// RehydrateParams reconstructs a persisted Entry from the store without
// re-validating domain invariants (the entry was valid when first stored; a
// citation may since have gone stale). It must only be used by the repository.
type RehydrateParams struct {
	ID          string
	ProjectID   string
	Type        MemoryType
	Content     string
	Confidence  Confidence
	Citations   []SourceCitation
	ContentHash string
	SourceKey   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Rehydrate rebuilds an Entry from persisted state. Infrastructure-only.
func Rehydrate(p RehydrateParams) Entry {
	return Entry{
		id:          p.ID,
		projectID:   p.ProjectID,
		memType:     p.Type,
		content:     p.Content,
		confidence:  p.Confidence,
		citations:   append([]SourceCitation(nil), p.Citations...),
		contentHash: p.ContentHash,
		sourceKey:   p.SourceKey,
		createdAt:   p.CreatedAt,
		updatedAt:   p.UpdatedAt,
	}
}

// ID returns the surrogate identity (may be empty before persistence).
func (e Entry) ID() string { return e.id }

// ProjectID returns the project the entry is scoped to.
func (e Entry) ProjectID() string { return e.projectID }

// Type returns the memory_type.
func (e Entry) Type() MemoryType { return e.memType }

// Content returns the knowledge statement.
func (e Entry) Content() string { return e.content }

// Confidence returns the entry's confidence level.
func (e Entry) Confidence() Confidence { return e.confidence }

// Citations returns a copy of the source citations.
func (e Entry) Citations() []SourceCitation {
	return append([]SourceCitation(nil), e.citations...)
}

// ChunkIDs returns the citation chunk ids (excluding external-only citations).
func (e Entry) ChunkIDs() []string {
	out := make([]string, 0, len(e.citations))
	for _, c := range e.citations {
		if c.ChunkID != "" {
			out = append(out, c.ChunkID)
		}
	}
	return out
}

// ContentHash returns the sha256 of the normalised content.
func (e Entry) ContentHash() string { return e.contentHash }

// SourceKey returns the idempotency discriminant derived from the citation set
// (AC-067: identical content+source is the same entry).
func (e Entry) SourceKey() string { return e.sourceKey }

// CreatedAt returns the creation timestamp.
func (e Entry) CreatedAt() time.Time { return e.createdAt }

// UpdatedAt returns the last-updated timestamp.
func (e Entry) UpdatedAt() time.Time { return e.updatedAt }

// HasFreshCitation reports whether at least one citation is still live (not
// stale). When every citation has been pruned the entry is retained but should be
// treated as historically weakened (COMP-026).
func (e Entry) HasFreshCitation() bool {
	for _, c := range e.citations {
		if !c.Stale {
			return true
		}
	}
	return false
}

func hashContent(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// sourceKey hashes the sorted, de-duplicated citation references so two entries
// citing the same sources (in any order) share an idempotency key.
func sourceKey(cits []SourceCitation) string {
	refs := make([]string, 0, len(cits))
	seen := make(map[string]struct{}, len(cits))
	for _, c := range cits {
		ref := c.ChunkID
		if ref == "" {
			ref = "ext:" + c.ExternalRef
		}
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	sum := sha256.Sum256([]byte(strings.Join(refs, "\x00")))
	return hex.EncodeToString(sum[:])
}
