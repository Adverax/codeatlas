# CARD-016: Platform Observability

**Status:** ready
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
**Review score:** —
**Started:** —
**Closed:** —
**Actual:** —
**Merge commit:** —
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

—
