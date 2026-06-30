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

—
