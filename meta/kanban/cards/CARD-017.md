# CARD-017: Ingestion worker scale-out + throughput

**Status:** in_progress
**Priority:** P2
**Category:** enabler
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/017-worker-scaleout
**Worktree:** ../codeatlas-card-017
**Source:** meta/architecture/handoff.md#increment-4
**Depends on:** CARD-004
**Review score:** —
**Started:** 2026-06-29T18:03:00Z
**Closed:** —
**Actual:** —
**Merge commit:** —
**Blocked by:** —

## What to implement

Harden the Job Queue Adapter (`internal/ingestion/queue/**.go`, COMP-008) and the `app/worker` entrypoint for horizontal scale-out. The goal is ≥10 concurrent indexing projects per organization (NFR-008) with total throughput of ≤15 min / 100k LOC (NFR-001).

**Competing-consumer idempotency** (ADR-0015, ADR-0010): N stateless worker replicas must be able to run simultaneously without duplicating work. Job claiming must use an atomic Redis operation (e.g. `SETNX` lease or stream consumer groups with `XAUTOCLAIM`) so only one worker processes a given job at a time. A crashed worker's lease expires and the job is re-claimed by another worker. Each `ProcessFile` step must be idempotent — calling it twice for the same file + snapshot must produce the same result.

**Intra-job parallel embedding** (ADR-0015): within a single ingestion job, files should be processed concurrently using a bounded goroutine pool (configurable `worker_concurrency`, default 8). The embedding calls to EXT-003 must be batched (batch size configurable, default 64 embeddings per request) and must respect API concurrency caps (max concurrent HTTP requests to EXT-003 configurable, default 4). Use `errgroup` or a semaphore for concurrency control.

**Throughput benchmark**: add a benchmark test `BenchIngestion_100kLOCWithin15Min` (AC-077) that clones a synthetic 100k-LOC repo and runs a full IngestionJob end-to-end in CI, asserting ≤900 s wall-clock.

**Concurrency test**: add `BenchIngestion_10ConcurrentProjectsNoContamination` (AC-084) that starts 10 ingestion jobs simultaneously and asserts all complete within 2× single-project time with no cross-project chunk contamination.

## Acceptance criteria

### NFR-001

**AC-077**
- Given: a Go repository with exactly 100 000 non-blank source lines
- When: a full IngestionJob runs from clone to IngestionJobCompleted
- Then: total wall-clock duration ≤ 900 s (15 min)
- Test: `BenchIngestion_100kLOCWithin15Min`

### NFR-008

**AC-084**
- Given: 10 projects each triggering an IngestionJob simultaneously
- When: all 10 jobs run concurrently
- Then: all 10 jobs complete within 2× the single-project indexing time; no cross-project chunk contamination observed
- Test: `BenchIngestion_10ConcurrentProjectsNoContamination`

## Architecture context

- **FR:** —
- **NFR:** NFR-001, NFR-008
- **ADR:** ADR-0015, ADR-0010
- **Components:** COMP-008 — Job Queue Adapter
- **Trace:** meta/architecture/trace.yml

## Worktree notes

—
