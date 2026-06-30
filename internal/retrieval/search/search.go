// Package search is the CTX-003 Hybrid Search Engine (COMP-018). In this
// increment it performs VECTOR-FIRST retrieval: it embeds the question and runs a
// pgvector ANN query (HNSW, cosine) over the project's active-snapshot chunks. The
// FTS/keyword side (CARD-008) and reranking (CARD-009) extend this engine later.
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
	// Score is the cosine similarity in [-1,1]; higher is more relevant.
	Score float64
}

// VectorQuery is one ANN request against the shared chunk schema.
type VectorQuery struct {
	// ProjectID scopes the search (FR-019 + ADR-0007): only this project's chunks
	// are searched.
	ProjectID string
	// SnapshotID optionally pins a specific snapshot; empty means the project's
	// most recent (active) snapshot.
	SnapshotID string
	// Vector is the query embedding (embed.Dim wide).
	Vector []float32
	// TopK bounds the number of nearest neighbours returned.
	TopK int
}

// VectorStore is the port over the shared PostgreSQL + pgvector schema (ADR-0007).
// The pgvector adapter satisfies it; tests use a seeded fake. It is read-only:
// CTX-003 never writes the chunk tables.
type VectorStore interface {
	// SearchByVector returns the TopK active-snapshot chunks nearest to q.Vector,
	// ordered by descending similarity. A project with no snapshot returns an
	// empty slice and a nil error.
	SearchByVector(ctx context.Context, q VectorQuery) ([]ChunkHit, error)
}

// Options tune the engine.
type Options struct {
	// TopK is the default number of neighbours fetched when a request does not
	// override it. Defaults to 20.
	TopK int
	// Timeout bounds a single retrieval (embed + ANN) so it cannot exceed the
	// NFR-003 budget. Defaults to 1s.
	Timeout time.Duration
}

func (o Options) normalized() Options {
	if o.TopK <= 0 {
		o.TopK = 20
	}
	if o.Timeout <= 0 {
		o.Timeout = time.Second
	}
	return o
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

// Retrieve embeds req.QueryText and returns the nearest active-snapshot chunks.
// The whole operation runs under the engine timeout (NFR-003): the deadline is
// derived from ctx, so a caller deadline tighter than the engine timeout wins.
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

	hits, err := e.store.SearchByVector(ctx, VectorQuery{
		ProjectID:  req.ProjectID,
		SnapshotID: req.SnapshotID,
		Vector:     vec,
		TopK:       topK,
	})
	if err != nil {
		return nil, fmt.Errorf("search: vector search: %w", err)
	}
	return hits, nil
}
