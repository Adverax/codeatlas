# CARD-016: Platform Observability

**Status:** done
**Priority:** P2
**Category:** enabler
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/016-platform-observability
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-4
**Depends on:** CARD-001
**Review score:** 8.5
**Started:** 2026-06-29T11:31:31Z
**Closed:** 2026-06-29T12:18:12Z
**Actual:** 0.1d
**Merge commit:** 87ceb8f
**Blocked by:** —

## What to implement

Implement the Platform Observability bounded context (CTX-006) providing shared observability infrastructure imported at event-emit points across all contexts.

The **Observability Collector** (`internal/observability/collector/**.go`, COMP-030) is a shared library package (not a service) that provides a structured logger (slog or zerolog) and a metrics emitter interface. Every context imports this package at event-emit points — `IngestionJobStarted`, each `FileIndexed`/`FileSkipped`/`FileFailed`, `IngestionJobCompleted`, `QuestionSubmitted`, retrieval_query, reranking, context_assembly, LLM call parameters, and `AnswerGenerated` with `token_count` and `cost_usd`. 100% of pipeline events must emit structured log entries and metrics (NFR-009, AC-085).

The **Metrics & Logs Store / Exposer** (`internal/observability/metrics/**.go`, COMP-031) exposes a Prometheus metrics endpoint (`/metrics`) and a stdout-structured-log stream. Key metrics (counters, histograms, gauges): `ingestion_files_indexed_total`, `ingestion_files_failed_total`, `ingestion_duration_seconds`, `retrieval_latency_seconds`, `reranking_latency_seconds`, `llm_latency_seconds`, `llm_token_count`, `llm_cost_usd`, `answer_latency_seconds`. All metrics must be labelled with `project_id` and `context` (ADR-0009).

The **Architecture Conformance Monitor** (`internal/observability/conformance/**.go`, COMP-032) implements an import-guard static check: no package in one bounded context may directly import internal packages from another bounded context (only shared interfaces and public contracts are allowed). This check must run as part of CI (a Go test that uses `golang.org/x/tools/go/packages` or `go-importcheck`) and must find zero violations (NFR-007, AC-083).

Wire the observability collector into existing emit points from CARD-004, CARD-005, CARD-006, CARD-007 as part of this card (audit and add missing `obs.Log(...)` / `obs.Metric(...)` calls).

## Acceptance criteria

### FR-024

**AC-071**
- Given: an IngestionJob that completes for a project with 200 files
- When: IngestionJobCompleted is emitted
- Then: metrics exposed: files_indexed, files_skipped, files_failed, chunks_created, embeddings_created, embeddings_reused, indexing_duration_ms
- Test: `TestObservability_IngestionMetricsEmittedOnCompletion`

**AC-072**
- Given: a SubmitQuestion that produces AnswerGenerated
- When: the answer event is emitted
- Then: metrics recorded: retrieval_latency_ms, reranking_latency_ms, llm_latency_ms, token_count, cost_usd, llm_model
- Test: `TestObservability_AnswerMetricsEmittedOnGeneration`

**AC-073**
- Given: an IngestionJob where 10 files failed
- When: IngestionJobPartiallyFailed is emitted
- Then: failed_indexing_count metric incremented by 10
- Test: `TestObservability_FailedFilesIncrementFailedCount`

### NFR-007

**AC-083**
- Given: the production codebase structured according to bounded-context boundaries
- When: a static dependency analysis tool runs
- Then: no package in context A directly imports internal packages from context B (only shared interfaces / public contracts are allowed)
- Test: `TestArchitecture_NoCrossContextDirectImports`

### NFR-009

**AC-085**
- Given: a complete end-to-end flow (ingest + ask + answer)
- When: the flow is executed once
- Then: structured log entries exist for: IngestionJobStarted, each FileIndexed/Skipped/Failed, IngestionJobCompleted, QuestionSubmitted, retrieval_query, reranking, context_assembly, LLM call parameters, AnswerGenerated with token_count and cost_usd
- Test: `TestObservability_AllPipelineStagesEmitLogs`

## Architecture context

- **FR:** FR-024
- **NFR:** NFR-007, NFR-009
- **ADR:** ADR-0009
- **Components:** COMP-030 — Observability Collector, COMP-031 — Metrics & Logs Store / Exposer, COMP-032 — Architecture Conformance Monitor
- **Trace:** meta/architecture/trace.yml

## Worktree notes

Implemented CTX-006 Platform Observability as a shared in-process library (ADR-0009),
zero new third-party dependencies (deliberately self-contained to keep the build green
offline — Prometheus text exposition format is emitted directly rather than via
client_golang).

Packages built:
- `internal/observability/metrics` (COMP-031): dependency-free, concurrency-safe metrics
  registry — Counter/Gauge/Histogram with labels, Prometheus text-exposition (v0.0.4)
  rendering, and an `http.Handler` for `/metrics`. Emit calls never block beyond a short
  mutex and never panic (label-arity mismatch and negative counter deltas are dropped).
  `platform.go` adds the foundation metric families (`panics_recovered_total`,
  `relay_events_delivered_total`, `relay_events_failed_total`, `http_requests_total`,
  `http_request_duration_seconds`); its EventDelivered/EventFailed satisfy the new
  `events.Metrics` interface.
- `internal/observability/collector` (COMP-030): the shared Collector contexts import at
  every pipeline emit point. Typed methods (IngestionJobStarted, File{Indexed,Skipped,
  Failed}, IngestionJobCompleted, IngestionJobPartiallyFailed, QuestionSubmitted,
  RetrievalQuery, Reranking, ContextAssembly, LLMCall, AnswerGenerated) each write a
  structured slog entry AND record metrics. All pipeline metrics carry `project_id` and
  `context` labels (ADR-0009). Metric names per the card: ingestion_files_indexed_total,
  ingestion_files_failed_total, ingestion_duration_seconds, retrieval_latency_seconds,
  reranking_latency_seconds, llm_latency_seconds, llm_token_count, llm_cost_usd,
  answer_latency_seconds, etc.
- `internal/observability/conformance` (COMP-032): stdlib `go/parser` import-guard. No
  context under internal/<ctx> may import another context's internal packages; the only
  permitted cross-context targets are `internal/platform` (shared kernel) and
  `internal/observability` (the ADR-0009 carve-out, encoded in `SharedContexts`).
  Runnable via `cmd/archcheck` and `make archcheck`.

Emit-point integration with the CARD-001 foundation:
- `app/server/server.go`: process-wide registry exposed at `/metrics`; recover middleware
  now increments `panics_recovered_total`; new request-metrics middleware records counts
  and latency.
- `internal/platform/events/relay.go`: added an optional `Metrics` interface +
  `UseMetrics`; PollOnce records delivered/failed per event. The platform package carries
  no dependency on observability (interface defined locally).
- `app/worker/worker.go`: attaches the platform metrics sink to the relay.

NOTE: CARD-004/005/006/007 (ingestion/retrieval emit sites) are not yet in this branch's
base — only the CARD-001 foundation is present. The Collector API and all emit methods
those cards require are implemented and unit-tested here; their call sites will import
`internal/observability/collector` when those cards land. No production cross-context
emit sites existed to wire beyond the foundation.

Tests (all green, `-race` clean, no infra): AC-071 IngestionMetricsEmittedOnCompletion,
AC-072 AnswerMetricsEmittedOnGeneration, AC-073 FailedFilesIncrementFailedCount, AC-085
AllPipelineStagesEmitLogs, AC-083 NoCrossContextDirectImports (+ synthetic-violation,
shared-library-allowed, test-file-ignored cases), plus metrics registry/handler/race
tests. `go build ./...`, `go vet ./...`, `go test ./...` all pass.

---

### Review cycle (kanban)

- **Build gate:** `go build` + `go test -race` + `make archcheck` PASSED.
- **Review 1/3 — 7.5** — 3 important: relay metrics to orphaned registry; AnswerGenerated double-observes histograms; raw URL path as metric label. → fix.
- **Review 2/3 — 7.0** — cycle-1 all resolved; 2 new important: worker /metrics bind error swallowed; app/server+app/worker untested. (findings 3→2, not stalled) → fix.
- **Review 3/3 — 8.5** — all resolved. crit 0, imp 0. Fast-fail bind (net.Listen probe), 7 new server/worker tests, configurable CODEATLAS_WORKER_METRICS_ADDR, method bucketing, Gauge NaN guard.
- **Severity gate:** 8.5 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-071/072/073/083/085 named tests all green.
- **Deferred minors (follow-up):** count panic-500s in http_requests_total (RED completeness); validate WorkerMetricsAddr non-empty; relay-only metrics constructor to avoid empty HTTP family stubs on the worker.
