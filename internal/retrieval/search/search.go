// Package search is the CTX-003 Hybrid Search Engine (COMP-018). It performs
// HYBRID retrieval (ADR-0013, postgres_native_hybrid): it embeds the question and,
// in a SINGLE SQL round-trip, runs BOTH a pgvector ANN query (HNSW, cosine) and a
// PostgreSQL full-text (FTS/GIN) keyword match over the project's active-snapshot
// chunks, then fuses them with Reciprocal Rank Fusion (RRF) over over-fetched
// candidates:
//
//	score = α/(k + vector_rank) + (1−α)/(k + keyword_rank)   (default α = 0.6, k = 60)
//
// RRF is rank-based, so it is immune to the scale mismatch between cosine similarity
// (~0.5–0.95) and ts_rank (~0.05–0.3) that a raw-score linear blend suffers.
//
// For exact-identifier queries (a single function/type/table/error-code token such
// as `ledger_entries`, `PaymentWebhookHandler`, `RECONCILIATION_FAILED`) the
// keyword weight is raised (α lowered) so a strong keyword match surfaces the right
// chunk even when vector similarity is weak (FR-011, AC-031/AC-032). Reranking
// (CARD-009) extends this engine later.
//
// Cross-context read model (ADR-0007, shared_db): CTX-003 reads the chunk and
// embedding TABLES that CTX-002 owns directly via its own SQL, NOT by importing
// CTX-002's Go packages (NFR-007). The row types below (ChunkHit) are CTX-003's
// OWN read model over that shared schema; they are intentionally independent of
// CTX-002's chunk.Chunk aggregate.
package search

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/adverax/codeatlas/internal/retrieval/embed"
)

// ChunkHit is one retrieved chunk in CTX-003's read model. It carries exactly the
// metadata later stages need for citations (FR-013): file path, line range,
// symbol, and the snapshot the chunk belongs to.
type ChunkHit struct {
	// ChunkID is the chunk row id (for dedup / neighbor expansion).
	ChunkID string
	// FilePath is the source file the chunk came from.
	FilePath string
	// StartLine and EndLine are the chunk's 1-based inclusive line range.
	StartLine int
	EndLine   int
	// SymbolName is the enclosing symbol when known (may be empty).
	SymbolName string
	// Language is the detected source language (may be empty).
	Language string
	// ChunkType classifies the chunk (markdown_section, text, sql, ...).
	ChunkType string
	// Content is the chunk text.
	Content string
	// SnapshotID is the active snapshot the chunk belongs to (citation provenance).
	SnapshotID string
	// CommitHash is the snapshot's commit (citation provenance).
	CommitHash string
	// Score is the final relevance score. In the vector-only path it is the cosine
	// similarity in [-1,1]; in the hybrid path it is the RRF fused score
	// (VectorScore + KeywordScore). Higher is better; hits are always returned in
	// descending Score order.
	Score float64
	// VectorScore is the vector side's RRF contribution α/(k+vector_rank) in the
	// hybrid path (0 when the chunk was found only by the keyword side). Exposed so
	// callers can see which signal contributed (observability / AC-031).
	VectorScore float64
	// KeywordScore is the keyword side's RRF contribution (1−α)/(k+keyword_rank) in
	// the hybrid path (0 when the chunk was found only by the vector side). A
	// KeywordScore > 0 proves the keyword side contributed the match (FR-011, AC-031).
	KeywordScore float64
}

// VectorQuery is one hybrid request against the shared chunk schema. Despite the
// historical name it carries BOTH the dense vector and the raw keyword text so the
// store can run vector ANN and FTS in one round-trip (ADR-0013). When QueryText is
// empty the store degrades to a pure vector-only search (backward compatible).
type VectorQuery struct {
	// ProjectID scopes the search (FR-019 + ADR-0007): only this project's chunks
	// are searched.
	ProjectID string
	// SnapshotID optionally pins a specific snapshot; empty means the project's
	// most recent (active) snapshot.
	SnapshotID string
	// Vector is the query embedding (embed.Dim wide).
	Vector []float32
	// QueryText is the raw (follow-up-resolved) keyword text fed to PostgreSQL FTS.
	// Empty selects the legacy vector-only path.
	QueryText string
	// VectorWeight is α in the hybrid formula: the weight on the vector component,
	// in [0,1]; the keyword component gets (1−α). Ignored on the vector-only path.
	VectorWeight float64
	// RRFK is the Reciprocal Rank Fusion constant in 1/(RRFK+rank); 0 selects the
	// default (defaultRRFK). Ignored on the vector-only path.
	RRFK int
	// CandidateMultiplier over-fetches TopK·multiplier candidates per side before
	// fusion so a chunk just outside TopK on one signal still competes; 0 selects the
	// default (defaultCandidateMultiplier). Ignored on the vector-only path.
	CandidateMultiplier int
	// TopK bounds the number of nearest neighbours returned.
	TopK int
}

// VectorStore is the port over the shared PostgreSQL + pgvector + FTS schema
// (ADR-0007, ADR-0013). The pgvector adapter satisfies it; tests use a seeded fake.
// It is read-only: CTX-003 never writes the chunk tables.
type VectorStore interface {
	// SearchByVector returns the TopK active-snapshot chunks for q, ordered by
	// descending Score. When q.QueryText is non-empty it runs the HYBRID query
	// (vector ANN + FTS keyword, combined with q.VectorWeight) in one round-trip;
	// when empty it runs vector-only. A project with no snapshot returns an empty
	// slice and a nil error.
	SearchByVector(ctx context.Context, q VectorQuery) ([]ChunkHit, error)
}

// HybridConfig tunes the FR-011 hybrid scoring formula. The weights are
// configurable (per deployment via internal/platform/config; per-project overrides
// are a future extension) so retrieval behaviour can be tuned without a rebuild.
type HybridConfig struct {
	// VectorWeight is the default α (weight on the vector component) for ordinary
	// natural-language questions. Range [0,1]; defaults to 0.6 (60% vector / 40%
	// keyword, ADR-0013).
	VectorWeight float64
	// IdentifierVectorWeight is α for queries detected as an exact technical
	// identifier (a single function/type/table/error-code token). It is lower than
	// VectorWeight so the keyword weight (1−α) rises above the default 0.4, letting
	// a strong keyword match dominate (FR-011, AC-032). Defaults to 0.3 ⇒ keyword
	// weight 0.7.
	IdentifierVectorWeight float64
	// RRFK is the Reciprocal Rank Fusion constant in 1/(RRFK+rank); a larger value
	// flattens the rank weighting. Defaults to defaultRRFK (60).
	RRFK int
	// CandidateMultiplier over-fetches TopK·multiplier candidates per retrieval side
	// before fusion. Defaults to defaultCandidateMultiplier (4).
	CandidateMultiplier int
}

func (h HybridConfig) normalized() HybridConfig {
	if h.VectorWeight <= 0 || h.VectorWeight > 1 {
		h.VectorWeight = 0.6
	}
	if h.IdentifierVectorWeight <= 0 || h.IdentifierVectorWeight > 1 {
		h.IdentifierVectorWeight = 0.3
	}
	if h.RRFK <= 0 {
		h.RRFK = defaultRRFK
	}
	if h.CandidateMultiplier <= 0 {
		h.CandidateMultiplier = defaultCandidateMultiplier
	}
	return h
}

// vectorWeightFor returns the effective α for query, lowering it (raising the
// keyword weight) when query is an exact-identifier query (AC-032).
func (h HybridConfig) vectorWeightFor(query string) float64 {
	if isIdentifierQuery(query) {
		return h.IdentifierVectorWeight
	}
	return h.VectorWeight
}

// Options tune the engine.
type Options struct {
	// TopK is the default number of neighbours fetched when a request does not
	// override it. Defaults to 20.
	TopK int
	// Timeout bounds a single retrieval (embed + hybrid query) so it cannot exceed
	// the NFR-003 budget. Defaults to 1s.
	Timeout time.Duration
	// Hybrid tunes the vector/keyword scoring weights (ADR-0013, FR-011).
	Hybrid HybridConfig
}

func (o Options) normalized() Options {
	if o.TopK <= 0 {
		o.TopK = 20
	}
	if o.Timeout <= 0 {
		o.Timeout = time.Second
	}
	o.Hybrid = o.Hybrid.normalized()
	return o
}

// defaultRRFK is the standard Reciprocal Rank Fusion constant (Cormack et al.): it
// damps the contribution of low ranks so no single side dominates. 60 is the widely
// used default.
const defaultRRFK = 60

// defaultCandidateMultiplier over-fetches TopK·multiplier candidates per retrieval
// side before fusion so a chunk just outside TopK on one signal but strong combined
// still competes (RRF over over-fetched candidates).
const defaultCandidateMultiplier = 4

// rrfContribution returns one retrieval side's Reciprocal Rank Fusion contribution
// for a chunk: weight/(rrfK+rank) for a 1-based rank, or 0 when that side did not
// rank the chunk (rank <= 0). RRF is RANK-based, so it is immune to the scale
// mismatch between cosine similarity (~0.5–0.95) and ts_rank (~0.05–0.3) that a
// raw-score linear blend suffers (FR-011, AC-031/AC-032). It is the single source of
// truth for the fusion math, mirrored by the SQL adapter (hybridSQL in pgvector.go)
// and exercised by tests.
func rrfContribution(weight float64, rank, rrfK int) float64 {
	if rank <= 0 {
		return 0
	}
	if rrfK <= 0 {
		rrfK = defaultRRFK
	}
	return weight / float64(rrfK+rank)
}

// identifierPattern matches a single programming-language identifier token:
// snake_case, camelCase, PascalCase, or SCREAMING_SNAKE error codes. It must start
// with a letter or underscore and contain only [A-Za-z0-9_].
var identifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// isIdentifierQuery reports whether q looks like an exact technical identifier
// rather than a natural-language question: a single whitespace-free token matching
// identifierPattern (e.g. `ledger_entries`, `reconcilePayments`,
// `PaymentWebhookHandler`, `RECONCILIATION_FAILED`, `user_accounts`). Such queries
// get a higher keyword weight (AC-032). A multi-word phrase is never an identifier
// query.
func isIdentifierQuery(q string) bool {
	q = strings.TrimSpace(q)
	if q == "" {
		return false
	}
	if strings.ContainsAny(q, " \t\r\n") {
		return false
	}
	return identifierPattern.MatchString(q)
}

// Engine embeds a question and runs the ANN search. It is safe for concurrent use.
type Engine struct {
	embedder embed.Client
	store    VectorStore
	opts     Options
}

// NewEngine builds the vector-search engine. embedder and store are required.
func NewEngine(embedder embed.Client, store VectorStore, opts Options) (*Engine, error) {
	if embedder == nil {
		return nil, fmt.Errorf("search: embedder is required")
	}
	if store == nil {
		return nil, fmt.Errorf("search: vector store is required")
	}
	return &Engine{embedder: embedder, store: store, opts: opts.normalized()}, nil
}

// Request is one retrieval request.
type Request struct {
	ProjectID  string
	SnapshotID string
	// QueryText is the (already follow-up-resolved) text to embed and search with.
	QueryText string
	// TopK overrides the engine default when > 0.
	TopK int
}

// Retrieve embeds req.QueryText and returns the best active-snapshot chunks using
// the hybrid (vector + keyword) score. The PUBLIC signature is unchanged from the
// vector-only increment: the keyword side and weighting are applied INSIDE the
// engine/store so callers (the Query & Conversation Service, CARD-007) are not
// affected. The whole operation runs under the engine timeout (NFR-003): the
// deadline is derived from ctx, so a caller deadline tighter than the engine
// timeout wins.
func (e *Engine) Retrieve(ctx context.Context, req Request) ([]ChunkHit, error) {
	if req.ProjectID == "" {
		return nil, fmt.Errorf("search: project id is required")
	}
	topK := req.TopK
	if topK <= 0 {
		topK = e.opts.TopK
	}

	ctx, cancel := context.WithTimeout(ctx, e.opts.Timeout)
	defer cancel()

	vec, err := e.embedder.EmbedQuery(ctx, req.QueryText)
	if err != nil {
		return nil, fmt.Errorf("search: embed query: %w", err)
	}

	// Choose the effective α: a lower weight (more keyword) for exact-identifier
	// queries (AC-032). The store runs vector ANN + FTS in one round-trip and
	// combines them with this weight (ADR-0013).
	hits, err := e.store.SearchByVector(ctx, VectorQuery{
		ProjectID:           req.ProjectID,
		SnapshotID:          req.SnapshotID,
		Vector:              vec,
		QueryText:           req.QueryText,
		VectorWeight:        e.opts.Hybrid.vectorWeightFor(req.QueryText),
		RRFK:                e.opts.Hybrid.RRFK,
		CandidateMultiplier: e.opts.Hybrid.CandidateMultiplier,
		TopK:                topK,
	})
	if err != nil {
		return nil, fmt.Errorf("search: hybrid search: %w", err)
	}
	return hits, nil
}
