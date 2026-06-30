# CARD-008: Hybrid search (FTS + pgvector HNSW)

**Status:** in_progress
**Priority:** P2
**Category:** feature
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/008-hybrid-search
**Worktree:** ../codeatlas-card-008
**Source:** meta/architecture/handoff.md#increment-2
**Depends on:** CARD-006
**Review score:** —
**Started:** 2026-06-30T07:06:00Z
**Closed:** —
**Actual:** —
**Merge commit:** —
**Blocked by:** —

## What to implement

Extend the Hybrid Search Engine (`internal/retrieval/search/**.go`, COMP-018) with the full-text search (FTS) keyword side, completing the hybrid search strategy defined in ADR-0013.

Add a `tsvector` column to the chunks table and a GIN index over it. Populate `tsvector` at insert time via a PostgreSQL trigger or application-level conversion. The FTS side must handle identifier-aware keyword matching — function names, type names, and SQL table names must be tokenized so they can be found by exact-match queries.

Implement a single SQL round-trip that combines vector ANN (pgvector HNSW) and keyword (FTS) search in one query using a configurable hybrid scoring formula: `final_score = α × vector_score + (1 − α) × keyword_score`. The default `α = 0.6` (60% vector). When the query is detected as an exact identifier (e.g. all tokens match a known programming-language token pattern or the query contains no spaces), increase the keyword weight above 0.4. The detection logic and weight values must be configurable per project.

The combined result set must be returned in score order. The retrieval p95 latency target over 100k chunks remains ≤1 s (NFR-003). Run `EXPLAIN ANALYZE` in integration tests to verify both index types are used.

## Acceptance criteria

### FR-011

**AC-030**
- Given: a repository with 500 chunks indexed and a conceptual question "How is error handling structured?"
- When: retrieval runs for that question
- Then: ≥3 semantically relevant chunks returned even if "error handling" exact phrase does not appear; vector search contributed to results
- Test: `TestRetrieval_VectorSearchFindsSemanticallyRelatedChunks`

**AC-031**
- Given: a repository containing a function named "reconcilePayments" and a query for "reconcilePayments"
- When: retrieval runs for that exact identifier query
- Then: chunk containing "reconcilePayments" is in top-3 results; keyword search contributed the match
- Test: `TestRetrieval_KeywordSearchFindsExactFunctionName`

**AC-032**
- Given: a query consisting entirely of a SQL table name "user_accounts"
- When: retrieval scoring is applied
- Then: keyword_score weight is increased above the default 0.4
- Test: `TestRetrieval_IdentifierQueryIncreasesKeywordWeight`

**AC-033**
- Given: an empty question string
- When: SubmitQuestion is called with it
- Then: returns 400 with error code "empty_question"; no retrieval performed
- Test: `TestSubmitQuestion_RejectsEmptyQuestion`

### NFR-003

**AC-079**
- Given: a project with 100 000 indexed chunks
- When: hybrid search (vector + keyword) runs for a representative query
- Then: p95 retrieval latency ≤ 1 000 ms
- Test: `BenchRetrieval_p95LatencyWithin1s`

## Architecture context

- **FR:** FR-011
- **NFR:** NFR-003
- **ADR:** ADR-0013
- **Components:** COMP-018 — Hybrid Search Engine
- **Trace:** meta/architecture/trace.yml

## Worktree notes

—
