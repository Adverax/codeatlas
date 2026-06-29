# ADR-0015: Ingestion Worker Scaling

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

NFR-008 requires the system to support ≥10 concurrent ingestion projects per organisation with horizontally scalable background workers. NFR-001 requires that a full ingestion run for a repository of ≤100k LOC completes within 15 minutes (≤900 s). These two NFRs together demand both breadth (many projects simultaneously) and depth (fast processing within a single large project), which implies intra-job parallelism on top of inter-job concurrency.

CON-001 includes Redis in the mandated stack, but its role — job queue, cache, or rate-limiter — is unspecified. FR-015 requires that ingestion runs asynchronously (202 Accepted pattern, AC-043, AC-044) so that large repository connections do not block the API. The ingestion pipeline must also tolerate EXT-003 (embedding model) rate limits and handle transient failures gracefully (AC-045).

The transport for job dispatch is related to the background integration mechanism chosen in DEC-011 (ADR-0011), but worker scaling is an independent dimension: even given a fixed transport, the question is whether workers are per-project affine or drawn from a shared pool.

## Decision

We adopt **shared_queue_competing_consumers**: `IngestionJob` records land on a durable queue (Redis stream or list, or the NATS work queue from ADR-0011); N stateless worker replicas compete to claim jobs at-least-once using an idempotent claim mechanism (e.g. `SETNX` or stream consumer groups). Within a claimed job, files are processed concurrently and embedding calls to EXT-003 are batched and issued in parallel up to a configurable concurrency cap. Redis additionally serves as the rate-limiter for EXT-003 calls and as the in-process cache for intermediate ingestion state.

This scales to NFR-008 by simply adding worker replicas without any project affinity or coordination. Parallel batched embedding directly addresses the NFR-001 time budget. Natural retry and back-pressure from the queue handle transient EXT-003 failures (AC-044, AC-045).

## Alternatives considered

### per_project_serial_worker
Assign one worker (goroutine or process) per project that processes its job serially file by file. This provides the simplest model with trivially clean per-project isolation and predictable per-project resource usage. However, a single 100k-LOC repository would process files one at a time, making NFR-001 difficult to meet without intra-job parallelism. Under uneven load, a large single project saturates one worker while others sit idle — a poor utilisation profile that makes NFR-008 harder to sustain under real workloads.

## Consequences

### Positive
- NFR-008 (≥10 concurrent projects) is satisfied by horizontal replica addition; no per-project worker assignment or routing table.
- Parallel, batched EXT-003 calls within a job directly attack the NFR-001 ≤15 min budget for 100k LOC.
- Idempotent job claiming (combined with the chunk content_hash deduplication from ADR-0005) ensures that a redelivered job does not produce duplicate chunks or embeddings.
- Natural back-pressure and retry semantics from the queue handle EXT-003 rate limits and transient failures (AC-044, AC-045) without bespoke retry logic in the worker.
- No cross-project contamination (AC-044): each job is scoped to a single project_id throughout its lifecycle.

### Negative
- Idempotent job claiming requires careful implementation (atomic claim + TTL + heartbeat to detect stalled workers); incorrect implementation leads to either lost jobs or duplicate processing.
- EXT-003 concurrency caps must be enforced via the Redis rate-limiter; workers must not fan out beyond the provider's rate limit, adding coordination complexity.
- Worker scaling couples to the transport chosen in ADR-0011; a change in transport (e.g. from Redis list to NATS work queue) requires updating the claim protocol.

### Neutral
- Redis serves triple duty (job queue, cache, rate-limiter); operational monitoring must distinguish queue depth, cache hit rate, and rate-limit metrics.
- The number of worker replicas and the per-job embedding concurrency cap are operational tuning parameters that must be documented and exposed as configuration.
- ADR-0005 chunk-level content_hash deduplication is the correctness companion to this ADR: it ensures that parallel workers handling overlapping chunk sets do not produce duplicates.

## References

- DEC-015 (resolved by this ADR)
- NFR-001 (indexing performance — ≤15 min for 100k LOC)
- NFR-008 (concurrent project scalability — ≥10 projects)
- CON-001 (Redis in mandated stack)
- FR-015 (async ingestion requirement)
- AC-043, AC-044, AC-045 (async, isolation, and error-handling acceptance criteria)
- EXT-003 (embedding model — concurrency cap target)
- ADR-0005 (chunk content_hash deduplication — idempotency companion)
- ADR-0010 (snapshot data model — defines job-to-snapshot relationship)
- ADR-0011 (background transport — determines queue mechanism for job dispatch)

## History

- 2026-06-29: Created — resolves DEC-015; establishes shared-queue competing-consumer pattern with intra-job parallel batched embedding to satisfy NFR-001 and NFR-008.
