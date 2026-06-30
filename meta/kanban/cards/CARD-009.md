# CARD-009: Reranking (optional with fallback)

**Status:** in_progress
**Priority:** P2
**Category:** feature
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/009-reranking
**Worktree:** ../codeatlas-card-009
**Source:** meta/architecture/handoff.md#increment-2
**Depends on:** CARD-008
**Review score:** —
**Started:** 2026-06-30T12:08:00Z
**Closed:** —
**Actual:** —
**Merge commit:** —
**Blocked by:** —

## What to implement

Implement the Reranker ACL (`internal/retrieval/rerank/**.go`, COMP-019) as an optional pipeline stage between the hybrid search results and the context assembler. The reranker calls EXT-004 (external reranker API) with the question and up to 50 candidate chunks, and re-orders them by question relevance.

The reranker is optional-with-fallback (ADR-0004): when no reranker is configured, or when EXT-004 is unreachable or returns an error, the pipeline must continue using the raw hybrid scores from COMP-018. The fallback must be transparent — `AnswerGenerated` is still emitted, no 5xx is returned to the user, and the failure is logged for observability.

When the reranker is enabled: call EXT-004 with the question text and the list of chunk texts/metadata; accept the re-ordered list; enforce a hard timeout so the entire reranking call completes within 2 s (NFR-004, AC-036). If the call exceeds the timeout, fall back to hybrid scores.

The reranker stage must improve ranking quality for domain-specific queries: Go HTTP handler-related files should rank above generic utility files that matched on low-signal keywords (AC-034).

Integration-test the graceful degradation path by simulating EXT-004 being unreachable (AC-035).

## Acceptance criteria

### FR-012

**AC-034**
- Given: 20 candidate chunks retrieved for a question about Go HTTP handlers
- When: the reranker (EXT-004) processes them
- Then: top-5 chunks after reranking contain handler-related Go files at higher rank than generic utility files that matched on lower-signal keywords
- Test: `TestReranking_ElevatesHigherRelevanceChunks`

**AC-035**
- Given: the reranker provider (EXT-004) is unreachable
- When: reranking is attempted
- Then: retrieval pipeline continues without reranking (raw hybrid scores used); AnswerGenerated still emitted; error logged but no 5xx returned to user
- Test: `TestReranking_GracefulDegradationOnProviderFailure`

**AC-036**
- Given: 50 candidate chunks to rerank under normal system load
- When: the reranker is called
- Then: reranking completes in ≤2 000 ms (p95)
- Test: `BenchReranking_CompletesWithin2s_p95`

### NFR-004

**AC-080**
- Given: 50 candidate chunks to be reranked
- When: the reranker (EXT-004) is called
- Then: p95 reranking latency ≤ 2 000 ms
- Test: `BenchReranking_p95LatencyWithin2s`

## Architecture context

- **FR:** FR-012
- **NFR:** NFR-004
- **ADR:** ADR-0004
- **Components:** COMP-019 — Reranker / ACL
- **Trace:** meta/architecture/trace.yml

## Worktree notes

### 2026-06-30 — Reranking ACL implemented (COMP-019, FR-012, ADR-0004, NFR-004)

New package `internal/retrieval/rerank/**` (owned by this card to avoid conflicts
with CARD-011/CARD-013):

- **Port:** `Reranker.Rerank(ctx, Request) ([]search.ChunkHit, error)` — re-orders
  the hybrid candidates by question relevance.
- **EXT-004 adapter:** `RESTReranker` (`rest.go`) over a Cohere/Jina-compatible
  cross-encoder rerank API (`POST {model,query,documents,top_n} -> {results:[{index,
  relevance_score}]}`). Sends per-chunk metadata (file path/type, symbol, language)
  in the document text so the cross-encoder weighs file type + symbol relevance
  (FR-012). Resilient: bounded per-attempt timeout, bounded retry w/ backoff,
  4xx fail-fast, 5xx/429/transport transient → `*UnavailableError`.
- **Stage (fallback invariant):** `Stage.Apply` NEVER errors. Fallback paths to raw
  FR-011 hybrid order: nil stage / nil reranker (no EXT-004), ≤1 candidate, EXT-004
  error/unreachable, over-budget (NFR-004 hard `context.WithTimeout`), malformed
  response. Caps to `MaxCandidates` (≤50, FR-012); overflow tail keeps raw order.
- **Observability:** successful rerank records `reranking_latency` via the existing
  `collector.Reranking` seam (Observer); failures logged, not recorded.

**Wiring seam (smallest edit):** `internal/retrieval/query/service.go` gained an
optional `Reranker` interface (`Apply(ctx,projectID,question,hits) []ChunkHit`, no
error), an additive `Options.Reranker` field, a `reranker` struct field, and ONE
step between `Retrieve` and `Assemble`. Query does NOT import the rerank package
(structural satisfaction), so no coupling with CARD-011/013. `generation` untouched.

**Config knob (additive):** `config.RerankerConfig` (endpoint/api_key/model/budget/
call_timeout/max_retries/max_candidates) + `CODEATLAS_RERANKER_*` env + validation.
Endpoint empty ⇒ reranking disabled (ADR-0004 optional).

**Tests:** AC-034 elevates handler Go files over utility files; AC-035 graceful
degradation on provider error AND unreachable REST endpoint; absent-reranker raw
order unchanged; over-budget + malformed-response fallback; latency recorded on
success; REST reorder/partial/retry/4xx/exhaustion; NFR-004 p95 ≤2s over 50
candidates + `BenchmarkReranking`; config env/validation. Fake reranker provided.

**Gates:** `go build ./...` (+`-tags=integration`), `go test ./...`, `go test -race`
(rerank), `go vet ./...`, `make archcheck` all green. NFR-007 respected (only
intra-context `search` + observability carve-out imports).

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race ./internal/retrieval/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 7.5** — rerank package airtight (fallback invariant has no error path, EXT-004 index mapping correct, no chunk dropped, NFR-004 real timeout, resilience solid). 1 important: reranker never wired into server.go → feature unreachable. → fix.
- **Review 2/3 — 9.0** — resolved, crit 0, imp 0. Endpoint-gated buildRerankerStage + query.Options.Reranker (typed-nil avoided belt-and-suspenders); permutation validation in Apply (fallback on non-permutation); near-budget timeout-cutover tests.
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-034 (ElevatesHigherRelevanceChunks) + AC-035 (GracefulDegradationOnProviderFailure) green; NFR-004 budget + permutation-fallback tested.
- **Deferred minors (follow-up):** add a service-level typed-nil test (empty RerankerConfig → s.reranker nil); reranker knobs validated when disabled (consistent w/ embedding/llm).
