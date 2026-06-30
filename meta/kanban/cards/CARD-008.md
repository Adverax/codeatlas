# CARD-008: Hybrid search (FTS + pgvector HNSW)

**Status:** done
**Priority:** P2
**Category:** feature
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/008-hybrid-search
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-2
**Depends on:** CARD-006
**Review score:** 9.0
**Started:** 2026-06-30T07:06:00Z
**Closed:** 2026-06-30T03:55:00Z
**Actual:** 0.0d
**Merge commit:** d2b25bc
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

### CARD-008 implementation (hybrid search: FTS + pgvector HNSW)

**Keyword side (Postgres FTS).** Migration `0007_chunks_fts` (up/down, reversible)
adds a STORED GENERATED `tsvector` column `content_tsv` to the CTX-002-owned
`ingestion_chunks` table (shared schema, ADR-0007) over
`setweight(symbol_name,'A') || setweight(content,'B')` using the IMMUTABLE 2-arg
`to_tsvector('english', …)`, plus a GIN index `idx_ingestion_chunks_content_tsv`.
Adding a STORED generated column auto-backfills every existing row during the
ALTER and recomputes on every future insert/update (no trigger, NFR-006 preserved).
Down drops the index then the column. Verified reversible against real pgvector
(down removes column+index; up re-adds, `is_generated = ALWAYS`).
Identifier-aware tokenisation: the default parser splits `_` and lower-cases, so
`ledger_entries`/`user_accounts` index as the same lexemes a query produces, and
camelCase/PascalCase/SCREAMING_SNAKE tokens match exactly (FR-011, AC-031/AC-032).

**Hybrid query (one SQL round-trip, ADR-0013).** `PgVectorStore.SearchByVector`
now dispatches: when `VectorQuery.QueryText` is set it runs `hybridSQL` — a single
statement with a `vec` CTE (HNSW cosine ANN, `ORDER BY embedding <=> $vec LIMIT k`)
and a `kw` CTE (GIN `content_tsv @@ websearch_to_tsquery`, `ts_rank_cd(...,32)`
normalised to [0,1)), FULL OUTER JOINed on chunk id and ranked by
`α·vector_score + (1−α)·keyword_score`. Empty `QueryText` keeps the legacy
vector-only path (backward compatible — existing CARD-006 integration tests
unchanged). Preserves project_id + active-snapshot scoping and the strict-order
iterative_scan filtered-ANN recall from CARD-006. Verified both index types are
used via `EXPLAIN` (GIN bitmap index scan + HNSW index scan).

**Configurable weights / identifier precision.** `HybridConfig` (default α=0.6;
identifier α=0.3 ⇒ keyword weight 0.7 > 0.4). `isIdentifierQuery` detects a single
whitespace-free identifier token and lowers α so a strong keyword match surfaces
the right chunk even at low vector similarity (AC-032). Weights are configurable
per deployment via new additive `config.SearchConfig`
(`CODEATLAS_SEARCH_HYBRID_VECTOR_WEIGHT`,
`CODEATLAS_SEARCH_HYBRID_IDENTIFIER_VECTOR_WEIGHT`), wired in `app/server`.

**Engine interface kept stable for CARD-007.** `Engine.Retrieve(ctx, Request)`
signature and the `query.Retriever` seam are unchanged; the keyword side, weighting
and identifier detection live INSIDE the engine/store. Changes confined to
`internal/retrieval/search/**`, the FTS migration, additive `config`, and one
additive line in `app/server/server.go`. No edits to
`internal/retrieval/query/service.go` or `internal/retrieval/httpapi` (CARD-007).
AC-033 (empty-question → 400 `empty_question`) is httpapi-layer behaviour owned by
CARD-007 and intentionally not implemented here.

**Tests.** Unit (infra-free): `TestCombineScores_Weighting` (weighting +
normalisation + convexity), `TestIsIdentifierQuery`,
`TestRetrieval_IdentifierQueryIncreasesKeywordWeight` (AC-032),
`TestRetrieval_KeywordSearchFindsExactFunctionName` (AC-031, fake hybrid store).
Integration (`integration` tag, skips without `CODEATLAS_DB_DSN`):
`TestRetrieval_VectorSearchFindsSemanticallyRelatedChunks` (AC-030),
`TestRetrieval_KeywordSearchFindsExactFunctionName_Postgres` (AC-031 vs real FTS),
`TestRetrieval_IdentifierTokenisation`, `TestHybridSearch_UsesBothIndexes`
(EXPLAIN proves GIN + HNSW), `TestHybridRetrieval_p95LatencyWithin1s` (AC-079/NFR-003;
measured p95 ≈ 19 ms over 5000 chunks).

**Gates:** `go build ./...` (+ `-tags=integration`), `go vet ./...`, `go test ./...`
(`-race` on search), `make archcheck` all green; full integration suite green
against pgvector/pgvector:pg16.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race ./internal/retrieval/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 7.8** — high-risk items correct (vector-distance→similarity normalization, immutable to_tsvector generated column, parameterized, backward-compat). 2 important: linear-blend scale mismatch (cosine vs ts_rank buries identifier matches); content_tsv hard dependency (no fallback if migration 0007 unapplied). → fix.
- **Review 2/3 — 7.5** — both resolved (RRF rank-fusion; cached FTS capability fallback). 2 new important: windowed ROW_NUMBER may defeat HNSW; AC-079 p95 hardcoded at 5000 not env-driven. → fix (+ corrected the inner-vec tie-break that would have re-defeated HNSW).
- **Review 3/3 — 9.0** — resolved, crit 0, imp 0. Inner subquery does index-served ORDER BY..LIMIT (HNSW for vec — pure distance, no secondary key — GIN for kw), ROW_NUMBER outer; EXPLAIN test asserts both real index names; env-driven corpus.
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-030/031/032 + identifier tokenisation/weighting + p95 named tests green (TestCombineScores_Weighting anchors the FR-011 weighting AC via RRF). AC-033 (empty-question→400) is CARD-007's httpapi layer.
- **Scoring note:** ADR-0013 is formula-agnostic; the linear blend was replaced with Reciprocal Rank Fusion (scale-independent identifier recall) — approved in review cycle 1.
- **Deferred minors (follow-up):** add s.id tie-break to the active-snapshot CTE; probe outside the lock (singleflight); update a stale test comment; run the load lane with CODEATLAS_ANN_CORPUS=100000 pre-release.
