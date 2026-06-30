// Package service implements the Agent Memory Service (COMP-024) of the CTX-004
// Agent Memory bounded context. It handles the StoreAgentMemory command (FR-022):
// it confirms that an entry's source citations reference chunks that actually
// exist (INV-011), constructs and validates the AgentMemory aggregate (INV-012),
// and persists it idempotently (AC-067), emitting an AgentMemoryStored event.
//
// The service depends only on ports it defines here (Repository, CitationValidator)
// — adapters live in internal/agentmemory/store. It imports no other bounded
// context (NFR-007).
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/adverax/codeatlas/internal/agentmemory/memory"
)

// CitationValidator cross-checks that the referenced chunk ids exist for a project
// before an entry is persisted (INV-011, COMP-026). It is the read seam onto the
// shared chunk schema (ADR-0007): only chunk ids returned as existing may back a
// persisted memory entry.
type CitationValidator interface {
	// ExistingChunks returns the subset of chunkIDs that exist for projectID.
	ExistingChunks(ctx context.Context, projectID string, chunkIDs []string) (map[string]bool, error)
}

// Repository persists AgentMemory entries (COMP-026). Upsert is idempotent on the
// entry's (project_id, content_hash, source_key): re-storing identical
// content+source refreshes updated_at and reports created=false (AC-067).
type Repository interface {
	Upsert(ctx context.Context, e memory.Entry) (stored memory.Entry, created bool, err error)
}

// Command is the StoreAgentMemory command input.
type Command struct {
	ProjectID  string
	Type       string
	Content    string
	Confidence string
	// ChunkIDs are the candidate source citations (chunk references). They are
	// cross-checked against the store; only existing chunks back the entry.
	ChunkIDs []string
	// ExternalRefs are optional non-chunk citations (e.g. an external doc URL).
	ExternalRefs []string
	// MinConfidence may RAISE the persistence gate; it is clamped so it can never
	// lower the gate below the domain default (INV-012). Blank uses the default.
	MinConfidence string
}

// AgentMemoryStored is the domain event emitted when an entry is persisted (it is
// emitted for both a fresh insert and an idempotent refresh).
type AgentMemoryStored struct {
	MemoryID   string
	ProjectID  string
	MemoryType string
	Confidence string
	ChunkIDs   []string
	Created    bool
	StoredAt   time.Time
}

// Result is the outcome of a successful StoreAgentMemory.
type Result struct {
	Entry   memory.Entry
	Created bool
	Event   AgentMemoryStored
}

// Service handles StoreAgentMemory commands.
type Service struct {
	repo   Repository
	valid  CitationValidator
	logger *slog.Logger
}

// Option configures a Service.
type Option func(*Service)

// WithLogger sets the structured logger (defaults to slog.Default()).
func WithLogger(l *slog.Logger) Option {
	return func(s *Service) {
		if l != nil {
			s.logger = l
		}
	}
}

// New builds the Agent Memory Service over a repository and a citation validator.
func New(repo Repository, valid CitationValidator, opts ...Option) *Service {
	s := &Service{repo: repo, valid: valid, logger: slog.Default()}
	for _, o := range opts {
		o(s)
	}
	return s
}

// StoreAgentMemory validates and persists an AgentMemory entry.
//
// Flow:
//  1. Domain validation against the RAW citations surfaces field errors early —
//     an invalid memory_type returns ErrInvalidMemoryType (AC-068, map to 422), a
//     below-threshold confidence returns ErrBelowConfidenceThreshold (INV-012),
//     and a command with no citation at all returns ErrNoCitation (AC-066).
//  2. The candidate chunk ids are cross-checked against the store; only existing
//     chunks are kept (INV-011). If none survive — an unconfirmed inference whose
//     citations point at no real chunk — the entry is rejected (AC-066).
//  3. The entry is rebuilt with the confirmed citation set and upserted
//     idempotently (AC-067). An AgentMemoryStored event is returned.
func (s *Service) StoreAgentMemory(ctx context.Context, cmd Command) (Result, error) {
	rawCitations := buildCitations(cmd.ChunkIDs, cmd.ExternalRefs)
	params := memory.Params{
		ProjectID:     cmd.ProjectID,
		Type:          memory.MemoryType(cmd.Type),
		Content:       cmd.Content,
		Confidence:    memory.Confidence(cmd.Confidence),
		Citations:     rawCitations,
		MinConfidence: memory.Confidence(cmd.MinConfidence),
	}

	// Step 1: domain validation (cheap, no I/O) — fails fast on bad fields.
	if _, err := memory.New(params); err != nil {
		return Result{}, err
	}

	// Step 2: confirm citations reference real chunks (INV-011). Chunk citations
	// are kept only when the validator confirms the chunk exists; external refs are
	// retained as additional provenance but never satisfy the invariant on their own.
	confirmed, err := s.confirmCitations(ctx, cmd.ProjectID, rawCitations)
	if err != nil {
		return Result{}, err
	}
	if !hasChunkCitation(confirmed) {
		// No surviving citation references an existing chunk — none supplied, the
		// referenced chunks do not exist, or only external refs were given: an
		// unconfirmed inference. External-only provenance never satisfies INV-011.
		// Not persisted (AC-066).
		return Result{}, memory.ErrNoCitation
	}

	// Step 3: rebuild with the confirmed citation set and persist idempotently.
	params.Citations = confirmed
	entry, err := memory.New(params)
	if err != nil {
		return Result{}, err
	}
	stored, created, err := s.repo.Upsert(ctx, entry)
	if err != nil {
		return Result{}, fmt.Errorf("service: store agent memory: %w", err)
	}

	evt := AgentMemoryStored{
		MemoryID:   stored.ID(),
		ProjectID:  stored.ProjectID(),
		MemoryType: string(stored.Type()),
		Confidence: string(stored.Confidence()),
		ChunkIDs:   stored.ChunkIDs(),
		Created:    created,
		StoredAt:   stored.UpdatedAt(),
	}
	s.logger.InfoContext(ctx, "agent memory stored",
		slog.String("memory_id", evt.MemoryID),
		slog.String("project_id", evt.ProjectID),
		slog.String("memory_type", evt.MemoryType),
		slog.Bool("created", created),
	)
	return Result{Entry: stored, Created: created, Event: evt}, nil
}

// confirmCitations keeps the chunk citations whose chunk id exists for the
// project (validated by the CitationValidator) and retains external-only
// citations as additional provenance. The returned slice may be shorter than the
// input (unconfirmed chunk references are dropped). Callers must still require at
// least one CONFIRMED chunk citation (hasChunkCitation) — external-only
// provenance alone does NOT satisfy INV-011.
func (s *Service) confirmCitations(ctx context.Context, projectID string, cits []memory.SourceCitation) ([]memory.SourceCitation, error) {
	chunkIDs := make([]string, 0, len(cits))
	for _, c := range cits {
		if c.ChunkID != "" {
			chunkIDs = append(chunkIDs, c.ChunkID)
		}
	}

	existing := map[string]bool{}
	if len(chunkIDs) > 0 {
		var err error
		existing, err = s.valid.ExistingChunks(ctx, projectID, chunkIDs)
		if err != nil {
			return nil, fmt.Errorf("service: validate citations: %w", err)
		}
	}

	confirmed := make([]memory.SourceCitation, 0, len(cits))
	for _, c := range cits {
		if c.ChunkID != "" {
			if existing[c.ChunkID] {
				confirmed = append(confirmed, c)
			}
			continue
		}
		// External-only citation: retained as additional provenance (it does not
		// count toward the INV-011 confirmed-chunk minimum).
		confirmed = append(confirmed, c)
	}
	return confirmed, nil
}

// hasChunkCitation reports whether at least one citation references a chunk.
// Within a confirmed citation set this means a validator-confirmed chunk;
// external-only citations do not count toward the INV-011 minimum.
func hasChunkCitation(cits []memory.SourceCitation) bool {
	for _, c := range cits {
		if strings.TrimSpace(c.ChunkID) != "" {
			return true
		}
	}
	return false
}

func buildCitations(chunkIDs, externalRefs []string) []memory.SourceCitation {
	out := make([]memory.SourceCitation, 0, len(chunkIDs)+len(externalRefs))
	for _, id := range chunkIDs {
		out = append(out, memory.SourceCitation{ChunkID: id})
	}
	for _, ref := range externalRefs {
		out = append(out, memory.SourceCitation{ExternalRef: ref})
	}
	return out
}

// IsValidationError reports whether err is a domain validation rejection (as
// opposed to an infrastructure failure), so a transport layer can map it to a 4xx
// (422 for an invalid memory_type, AC-068).
func IsValidationError(err error) bool {
	switch {
	case errors.Is(err, memory.ErrProjectRequired),
		errors.Is(err, memory.ErrInvalidMemoryType),
		errors.Is(err, memory.ErrContentRequired),
		errors.Is(err, memory.ErrInvalidConfidence),
		errors.Is(err, memory.ErrNoCitation),
		errors.Is(err, memory.ErrBelowConfidenceThreshold):
		return true
	default:
		return false
	}
}
