// Package rerank is the CTX-003 Reranker ACL (COMP-019, FR-012) — an OPTIONAL
// pipeline stage inserted between hybrid retrieval (COMP-018) and context assembly.
// When configured it calls the external cross-encoder reranker (EXT-004) with the
// question and up to MaxCandidates retrieved chunks and re-orders them by question
// relevance, considering — where the metadata is available — relevance, freshness,
// file type, chunk proximity, symbol metadata, documentation quality and reference
// frequency (the candidate documents carry that metadata in their text).
//
// Optional-with-fallback (ADR-0004): the stage NEVER fails a query. When no
// reranker is configured, or EXT-004 is unreachable / errors / exceeds the NFR-004
// budget, Apply returns the candidates in their raw FR-011 hybrid-score order
// (graceful degradation, AC-035). The reordering and the fallback are the only two
// outcomes — there is no error path out of Apply.
//
// Ports & adapters: Reranker is the port; RESTReranker (rest.go) is the EXT-004
// adapter; tests inject a fake. Observability (NFR-009): a successful rerank records
// the reranking_latency histogram through the Observer (the collector carve-out).
//
// Bounded-context isolation (NFR-007): this package belongs to CTX-003 (retrieval),
// so importing internal/retrieval/search is intra-context; importing
// internal/observability is the explicit ADR-0009 carve-out.
package rerank

import (
	"context"
	"log/slog"
	"time"

	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// Reranker is the EXT-004 port (ADR-0004): re-score retrieved candidates by their
// relevance to the question and return them in the new order. Implementations may
// fail (provider unreachable, timeout, bad response); the Stage wrapper turns any
// such failure into the FR-011 raw-order fallback, so SubmitQuestion never fails
// because of reranking (AC-035).
type Reranker interface {
	Rerank(ctx context.Context, req Request) ([]search.ChunkHit, error)
}

// Request is one reranking call: the question and the candidate chunks to reorder.
// Candidates are already in descending hybrid-score order (FR-011); a Reranker must
// return a re-ordering of exactly those candidates.
type Request struct {
	// ProjectID scopes the call for observability labelling.
	ProjectID string
	// Question is the (follow-up-resolved) natural-language question.
	Question string
	// Candidates are the retrieved chunks to re-score, best-hybrid-first.
	Candidates []search.ChunkHit
}

// Observer is the observability seam (COMP-030, ADR-0009): a successful rerank
// records its latency for the NFR-004 budget metric. *collector.Collector satisfies
// it; a nil Observer defaults to a no-op.
type Observer interface {
	Reranking(ctx context.Context, projectID string, latency time.Duration)
}

type noopObserver struct{}

func (noopObserver) Reranking(context.Context, string, time.Duration) {}

// Default budget and candidate cap (NFR-004 / FR-012).
const (
	// DefaultBudget is the hard wall-clock cap on a single reranking call (NFR-004
	// p95 ≤ 2 s). Exceeding it triggers the raw-order fallback.
	DefaultBudget = 2 * time.Second
	// DefaultMaxCandidates is the FR-012 cap on how many top candidates are sent to
	// EXT-004 (up to 50).
	DefaultMaxCandidates = 50
)

// Options tune the Stage.
type Options struct {
	// Budget is the hard wall-clock cap on a reranking call (NFR-004). The Stage
	// derives a child context with this deadline; exceeding it falls back to the raw
	// hybrid order. Defaults to DefaultBudget.
	Budget time.Duration
	// MaxCandidates caps how many top candidates are reranked (FR-012). Candidates
	// beyond the cap keep their raw hybrid order and are appended after the reranked
	// head. Defaults to DefaultMaxCandidates.
	MaxCandidates int
}

func (o Options) normalized() Options {
	if o.Budget <= 0 {
		o.Budget = DefaultBudget
	}
	if o.MaxCandidates <= 0 {
		o.MaxCandidates = DefaultMaxCandidates
	}
	return o
}

// Stage is the optional reranking pipeline step. It wraps a Reranker with the
// ADR-0004 fallback, the NFR-004 timeout budget, and observability. It is safe for
// concurrent use. A Stage with a nil Reranker (or a nil *Stage) is a transparent
// pass-through, which is the no-EXT-004 deployment.
type Stage struct {
	reranker      Reranker
	obs           Observer
	log           *slog.Logger
	budget        time.Duration
	maxCandidates int
}

// NewStage builds a reranking stage. reranker may be nil (the stage becomes a
// pass-through — the no-reranker deployment of ADR-0004). obs may be nil (a no-op is
// used); log may be nil (slog.Default() is used).
func NewStage(reranker Reranker, obs Observer, log *slog.Logger, opts Options) *Stage {
	if obs == nil {
		obs = noopObserver{}
	}
	if log == nil {
		log = slog.Default()
	}
	opts = opts.normalized()
	return &Stage{
		reranker:      reranker,
		obs:           obs,
		log:           log,
		budget:        opts.Budget,
		maxCandidates: opts.MaxCandidates,
	}
}

// Apply reorders hits by question relevance via EXT-004, falling back to the raw
// hybrid order on any failure. It NEVER returns an error (AC-035): the returned
// slice is always a complete reordering of hits (no chunk is dropped or added).
//
// Fallback paths:
//   - no reranker configured (nil stage / nil Reranker) → raw order unchanged;
//   - 0 or 1 candidate (nothing to reorder)            → raw order unchanged;
//   - EXT-004 error / unreachable / over budget         → raw order, failure logged;
//   - malformed reranker response (wrong size / empty)  → raw order, failure logged.
func (s *Stage) Apply(ctx context.Context, projectID, question string, hits []search.ChunkHit) []search.ChunkHit {
	if s == nil || s.reranker == nil || len(hits) <= 1 {
		return hits
	}

	// FR-012: rerank only the top MaxCandidates; anything beyond the cap keeps its raw
	// hybrid order and is appended after the reranked head so no chunk is lost.
	candidates := hits
	var overflow []search.ChunkHit
	if s.maxCandidates > 0 && len(hits) > s.maxCandidates {
		candidates = hits[:s.maxCandidates:s.maxCandidates]
		overflow = hits[s.maxCandidates:]
	}

	// NFR-004: bound the whole call to the budget. A caller deadline tighter than the
	// budget still wins (the child context inherits the earlier deadline).
	rctx, cancel := context.WithTimeout(ctx, s.budget)
	defer cancel()

	start := time.Now()
	reranked, err := s.reranker.Rerank(rctx, Request{
		ProjectID:  projectID,
		Question:   question,
		Candidates: candidates,
	})
	latency := time.Since(start)

	if err != nil {
		// AC-035 graceful degradation: keep the raw hybrid order, log for observability,
		// never propagate the failure to the query.
		s.log.LogAttrs(ctx, slog.LevelWarn, "reranking_failed_fallback_to_hybrid",
			slog.String("context", "retrieval"),
			slog.String("project_id", projectID),
			slog.String("error", err.Error()))
		return hits
	}
	if len(reranked) != len(candidates) {
		// A reranker must return a re-ordering of exactly the candidates it was given;
		// a wrong-sized response is untrustworthy, so fall back rather than risk losing
		// or duplicating chunks.
		s.log.LogAttrs(ctx, slog.LevelWarn, "reranking_malformed_response_fallback_to_hybrid",
			slog.String("context", "retrieval"),
			slog.String("project_id", projectID),
			slog.Int("want", len(candidates)),
			slog.Int("got", len(reranked)))
		return hits
	}
	// Defence-in-depth (INV-009): a right-sized response with duplicate or foreign
	// chunk IDs would silently drop or inject chunks. Validate that reranked is a
	// true permutation of candidates before trusting it.
	if !isValidPermutation(candidates, reranked) {
		s.log.LogAttrs(ctx, slog.LevelWarn, "reranking_invalid_permutation_fallback_to_hybrid",
			slog.String("context", "retrieval"),
			slog.String("project_id", projectID))
		return hits
	}

	s.obs.Reranking(ctx, projectID, latency)

	if len(overflow) == 0 {
		return reranked
	}
	out := make([]search.ChunkHit, 0, len(reranked)+len(overflow))
	out = append(out, reranked...)
	out = append(out, overflow...)
	return out
}

// isValidPermutation reports whether reranked is a true permutation of candidates:
// same multiset of ChunkIDs, no duplicates, no foreign IDs. It is used as a
// defence-in-depth check after the reranker returns a right-sized slice, to prevent
// a buggy or adversarial port from silently dropping or injecting chunks (INV-009).
func isValidPermutation(candidates, reranked []search.ChunkHit) bool {
	counts := make(map[string]int, len(candidates))
	for _, h := range candidates {
		counts[h.ChunkID]++
	}
	for _, h := range reranked {
		if counts[h.ChunkID] <= 0 {
			return false // foreign ID or already-seen duplicate
		}
		counts[h.ChunkID]--
	}
	return true
}
