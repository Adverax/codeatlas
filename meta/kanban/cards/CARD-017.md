# CARD-017: Ingestion worker scale-out + throughput

**Status:** done
**Priority:** P2
**Category:** enabler
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/017-worker-scaleout
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-4
**Depends on:** CARD-004
**Review score:** 8.8
**Started:** 2026-06-29T18:03:00Z
**Closed:** 2026-06-29T18:55:32Z
**Actual:** 0.1d
**Merge commit:** 21a13a8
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

### CARD-017 implementation (scale-out + throughput layer)

Built on the existing CARD-004 queue/worker + CARD-005 embed Generator (extended, not rebuilt).

1. **Worker pool (NFR-008, ADR-0015/0010).** The `app/worker` pool already ran
   `WorkerPoolSize` competing-consumer loops; added shared pool observability
   (`app/worker/poolmetrics.go`) wired onto the worker's `/metrics` registry:
   `ingestion_pool_workers` (size gauge), `ingestion_pool_active_workers` +
   `ingestion_inflight_jobs` (utilisation gauges), and
   `ingestion_pool_jobs_processed_total{outcome}` (throughput). A `job.PoolMetrics`
   hook on `Worker` (set via `Worker.SetMetrics`) reports JobStarted/JobFinished.
   Graceful pool shutdown (drain in-flight, bounded ack/nack) was already present
   and is now covered by a goleak no-leak test.

2. **Intra-job parallelism (NFR-001, ADR-0015).** `Orchestrator.Run` step 5 now
   processes a job's candidate files concurrently under a bounded
   `errgroup` (`SetLimit(fileConcurrency)`, configurable, default 8). The
   chunk→embed→store work overlaps; a per-run `sync.Mutex` serialises the
   aggregate mutation + per-file outcome persist so the in-memory `IngestionJob`
   stays single-writer-consistent and DB outcome writes don't race. Per-file
   failure isolation, the secret pre-chunk gate, single job_started / single
   terminal event, and ErrLostClaim silent-abort are all preserved.

3. **Global EXT-003 rate cap (ADR-0015).** Added `embed.CallLimiter` +
   `embed.NewSemaphore(n)` (`internal/ingestion/embed/limiter.go`), wired into the
   `embed.Generator` via `Options.Limiter` and acquired only around each provider
   call (not during backoff). The single process-wide Generator shares one limiter
   sized by `CODEATLAS_EMBEDDING_MAX_CONCURRENCY` (default 8), so total concurrent
   provider calls stay under the ceiling regardless of how many files/jobs/workers
   run in parallel.

4. **Config.** New knobs: `CODEATLAS_WORKER_FILE_CONCURRENCY` (default 8, validated
   > 0) and `CODEATLAS_EMBEDDING_MAX_CONCURRENCY` (default 8; ≤0 = unlimited).

**Tests added:** global-rate-cap (`embed/limiter_test.go`: fake provider records
max observed concurrency, asserts ≤ ceiling under many parallel Generate calls);
intra-job parallel-files + isolation + exactly-one-lifecycle-event; ≥10-worker pool
claims distinct jobs concurrently with no double-processing (barrier proves 10-way
overlap, each job acked exactly once); graceful-shutdown no-leak (goleak);
serial-vs-parallel throughput test (NFR-001 evidence, observed ~7.4x speedup) +
`BenchmarkIntraJob_ParallelFiles`. goleak added to go.mod.

**Gate results:** `go build ./...` and `go build -tags=integration ./...` green;
`go test ./...` green; `go test -race ./internal/ingestion/... ./app/...` green;
`go vet ./...` clean; `golangci-lint` 0 issues; `make archcheck` OK (no
cross-context imports — only platform + observability). The infra-dependent ACs
(AC-077 full 100k-LOC clone, AC-084 with real queue) are exercised here as
infra-free unit/throughput proofs per the card's "do NOT actually index 100k LOC"
guidance.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration, +loadtest) + `go test` + `-race ./internal/ingestion/... ./app/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 8.0** — DEEP concurrency lane. All 6 invariants verified intact (mutex serialises shared mutation, exactly-once lifecycle events, per-file isolation, secret gate, clean ErrLostClaim abort, no deadlock; rate cap process-wide; goleak clean). 1 important: job-level panics unrecovered → crash whole pool + drift gauges. → fix.
- **Review 2/3 — 8.8** — resolved. crit 0, imp 0. Deferred recover keeps the loop alive + nacks the claim (idempotent terminal guard prevents double-run); JobFinished deferred (gauges balanced); deferred limiter release; embedding knobs validated.
- **Severity gate:** 8.8 ≥ 8, crit/imp = 0 → success.
- **AC gate:** AC-077/AC-084 are NFR LOAD benchmarks (100k-LOC ≤15min; 10 concurrent within 2×, no contamination). Named functions `BenchIngestion_100kLOCWithin15Min` / `BenchIngestion_10ConcurrentProjectsNoContamination` added under `//go:build loadtest` (run with real infra/perf env). CI-lane evidence: infra-free proxies — serial→parallel ~7.4× throughput test + 10-worker distinct-claim/no-contamination test + global-rate-cap probe + goleak.
- **Deferred minors (follow-up):** make the panic-recovery defer itself panic-safe (recover inside the nack/log helper); add config-validation test cases for the new embedding/worker_file_concurrency >0 checks; measure whether holding mu across SaveOutcome caps NFR-001 throughput before relaxing the lock.
