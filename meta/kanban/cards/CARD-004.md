# CARD-004: Ingestion pipeline core

**Status:** done
**Priority:** P1
**Category:** enabler
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/004-ingestion-core
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-1
**Depends on:** CARD-001, CARD-003
**Review score:** 8.5
**Started:** 2026-06-29T13:21:49Z
**Closed:** 2026-06-29T17:10:01Z
**Actual:** 0.5d
**Merge commit:** df55ce3
**Blocked by:** —

## What to implement

Implement the Ingestion bounded context orchestration layer (CTX-002). The Ingestion Orchestrator (`internal/ingestion/job/**.go`, COMP-007) subscribes to the outbox relay for `RepositoryConnected` / `ReindexTriggered` events and creates an `IngestionJob` record, then claims work via the Job Queue Adapter.

The Job Queue Adapter (`internal/ingestion/queue/**.go`, COMP-008) implements Redis competing-consumer semantics (ADR-0015): workers use `BRPOPLPUSH` (or streams with consumer groups) to claim jobs atomically. The queue must support N stateless replicas — job claiming is idempotent so a crashed worker's job is re-queued after a visibility timeout.

The Repository Cloner (`internal/ingestion/clone/**.go`, COMP-009) clones the target repo at the specified commit using the stored PAT via HTTPS. Clones go to a temporary directory. Git ACL means only read operations are performed — never write-back to the remote.

The Structure Detector & Exclusion Filter (`internal/ingestion/detect/**.go`, COMP-010) walks the cloned tree, applies project exclusion rules (from COMP-004), and skips binary files, empty files, and explicitly excluded paths. It emits `FileSkipped` for each skipped file.

The Secret Scanner (`internal/ingestion/secret/**.go`, COMP-011) runs on each candidate file using gitleaks-style regex/entropy rules (ADR-0014). When a secret is detected: emit `SecretDetected` (with `secret_type` and `file_path` — never the secret value), emit `FileSkipped` with `skip_reason=secret_detected`, and skip the file entirely — no chunk is created, no call to the embedding model. This is a hard security invariant (INV-008, NFR-005).

Per-file failure isolation (ADR per FR-016): each file is processed in its own error boundary. A panic or error in one file must not crash the job — log the failure, emit `FileFailed`, and continue to the next file.

The Ingestion Event Publisher (`internal/ingestion/events/**.go`, COMP-016) publishes `IngestionJobStarted`, `IngestionJobCompleted`, `IngestionJobPartiallyFailed`, `FileIndexed`, `FileSkipped`, `FileFailed`, and `SecretDetected` via the outbox.

## Acceptance criteria

### FR-015

**AC-043**
- Given: a repository with 10 000 source files
- When: ConnectRepository is submitted and POL-001 fires
- Then: API returns 202 Accepted immediately; IngestionJobStarted emitted asynchronously; user can query project status without waiting
- Test: `TestIngestion_Returns202ImmediatelyForLargeRepo`

**AC-044**
- Given: two separate projects simultaneously triggering ingestion jobs
- When: both IngestionJobs run concurrently
- Then: chunks and embeddings from project A do not appear in project B's snapshot; both jobs complete independently
- Test: `TestIngestion_TwoConcurrentJobsDoNotCrossContaminate`

**AC-045**
- Given: the embedding model provider (EXT-003) returns 500 for all requests during an ingestion run
- When: the IngestionJob attempts to embed chunks
- Then: job records all files as failed; IngestionJobPartiallyFailed or IngestionJobFailed emitted; error details exposed in observability metrics
- Test: `TestIngestion_HandlesEmbeddingProviderFailure`

**AC-088**
- Given: an IngestionJob that has processed all files and calls CompleteIngestion
- When: IngestionJobCompleted is emitted
- Then: the job record carries a non-null snapshot_id referencing a persisted snapshot
- Test: `TestIngestion_CompletedJobHasSnapshotID`

### FR-016

**AC-046**
- Given: an ingestion job processing 100 files where file 42 has an invalid Go syntax
- When: ProcessFile runs for file 42
- Then: FileFailed emitted for file 42 with parser=go_ast, error_message=<parse error>, timestamp set; IngestionJob continues to file 43
- Test: `TestIngestion_FailedFileLoggedAndPipelineContinues`

**AC-047**
- Given: an ingestion job where all 100 files fail to parse
- When: CompleteIngestion is called
- Then: IngestionJobPartiallyFailed emitted (not IngestionJobCompleted); job status is "partially_failed"; all 100 failure records present
- Test: `TestIngestion_AllFilesFailedProducesPartiallyFailed`

**AC-048**
- Given: a file that fails during embedding (not parsing)
- When: FileFailed is recorded
- Then: record includes file_path, parser="embedding", error_message, and timestamp
- Test: `TestIngestion_FailedEmbeddingRecordedWithCorrectParser`

### FR-018

**AC-051**
- Given: a file containing a hard-coded AWS API key ("AKIAIOSFODNN7EXAMPLE...")
- When: ProcessFile scans the file during ingestion
- Then: SecretDetected emitted with secret_type=api_key and file_path (no secret value); FileSkipped emitted with skip_reason=secret_detected; no chunk created; no call to EXT-003
- Test: `TestSecretDetection_AWSKeyTriggerSkipAndWarning`

**AC-052**
- Given: a Go source file containing no secrets, only business logic
- When: ProcessFile scans it
- Then: no SecretDetected emitted; file indexed normally via FileIndexed
- Test: `TestSecretDetection_NoFalsePositiveOnCleanFile`

**AC-053**
- Given: a .env file containing DATABASE_URL and API_SECRET variables
- When: ProcessFile encounters it
- Then: SecretDetected emitted with secret_type=env_file; FileSkipped emitted; entire file excluded from chunks
- Test: `TestSecretDetection_EnvFileAlwaysExcluded`

**AC-054**
- Given: a file with a detected secret
- When: the entire ingestion job completes
- Then: no chunk in any snapshot for that project contains any value from that file; EXT-003 received zero calls for that file
- Test: `TestSecretDetection_NoSecretValueStoredOrSentToEmbedding`

### NFR-005

**AC-081**
- Given: a repository where 5 files contain various secret types
- When: a full IngestionJob runs and completes
- Then: 0 chunks in the database contain any secret value from those files; 0 calls to EXT-002 or EXT-003 include secret values in their payloads
- Test: `TestSecurity_NoSecretInChunksOrLLMPayloads`

## Architecture context

- **FR:** FR-015, FR-016, FR-018
- **NFR:** NFR-005
- **ADR:** ADR-0011, ADR-0015, ADR-0014
- **Components:** COMP-007 — Ingestion Orchestrator, COMP-008 — Job Queue Adapter, COMP-009 — Repository Cloner / Git ACL, COMP-010 — Structure Detector & Exclusion Filter, COMP-011 — Secret Scanner, COMP-016 — Ingestion Event Publisher
- **Trace:** meta/architecture/trace.yml

## Worktree notes

### Summary

Implemented the CTX-002 Ingestion orchestration layer on the Wave 1–3 base:

- **IngestionJob aggregate (AGG-002)** — `internal/ingestion/job/job.go`, pure
  domain. Enforces INV-003 (terminal frozen), INV-004 (failed records carry
  file_path/parser/error/timestamp, validated at record time), INV-005 (completed
  ⇒ non-null snapshot_id). A property test per invariant in `property_test.go`.
- **Orchestrator (COMP-007)** — `orchestrator.go`: clone → detect → per-file
  ProcessFile (secret gate → chunk/embed) → snapshot → complete. Per-file failure
  isolation incl. panic recovery (FR-016); all-failed → IngestionJobPartiallyFailed.
- **Event Consumer (POL-001/POL-002)** — `consumer.go`: subscribes to
  `project.repository_connected` / `project.reindex_triggered` on the outbox relay.
  Idempotent via a deterministic job id (UUIDv5 of trigger event id) + a
  `trigger_event_id UNIQUE` insert (at-least-once safe).
- **Job Queue Adapter (COMP-008, ADR-0015)** — `queue/queue.go`: Redis
  competing-consumer (BRPOPLPUSH + SET NX claim, visibility timeout, crash
  recovery, idempotent enqueue).
- **Worker** — `worker.go`: claims one job at a time, heartbeats, acks/nacks;
  graceful shutdown. Wired into `app/worker`.
- **Repository Cloner / Git ACL (COMP-009)** — `clone/clone.go`: read-only HTTPS
  clone, token redacted from logs, retry w/ backoff+jitter, ctx deadlines.
- **Structure Detector & Exclusion Filter (COMP-010)** — `detect/detect.go`:
  exclusion rules (glob + `!` re-include), binary/empty/generated skips, language
  detection.
- **Secret Scanner (COMP-011, ADR-0014)** — `secret/secret.go`: gitleaks-style
  curated ruleset + Shannon entropy + always-skip `.env`/cert extensions; the
  `Finding` structurally cannot carry a secret value (INV-008 / NFR-005).
- **Event Publisher (COMP-016)** — `events/events.go` + `jobpg/pgstore.go`:
  events written in the SAME tx as the state change (outbox, ADR-0011).
- **Migration 0004** — `ingestion_jobs` / `ingestion_file_outcomes` /
  `ingestion_snapshots` with CHECK constraints backing INV-003/004/005 (up+down).
- **Tests** — unit + property + secret zero-leak (each type detected, file
  excluded, no value in any event or Indexer call) + idempotent-consumption +
  per-file-failure-isolation + concurrent-no-cross-contamination; integration-
  tagged tests for the Redis queue and the pg store (skip without infra).

Results: `go build ./...` (+ `-tags=integration`), `go test ./...`, `go vet ./...`,
`golangci-lint run`, and `make archcheck` all green.

### Token-flow design

The repository PAT is stored encrypted in CTX-001's `repository_connections` table
and must never travel in an event (`RepositoryConnected` carries only `token_ref`).
To clone without importing CTX-001 (NFR-007), I added a platform-level seam,
`internal/platform/credentials` (a `Resolver` port + a pgx/AES-256-GCM adapter):
ingestion resolves `token_ref` ("repository_connections/<project_id>") → decrypted
token at clone time using the shared `CODEATLAS_PROJECTS_ENCRYPTION_KEY`, reading
the shared encrypted store directly. Trade-off: the credential's at-rest format
(nonce‖ciphertext) is now known to two packages (CTX-001's cipher and this
platform decrypter) — an acceptable shared-kernel duplication that keeps the
context boundary clean and keeps the secret out of every event and log.

### Per-aggregate event ordering

This is the first producer of a same-aggregate ordered event series (one
IngestionJob emits JobStarted → File* → Completed). Ordering is guaranteed by
**single-worker-per-job**: a job is claimed atomically (BRPOPLPUSH + SET NX) by
exactly one worker, which owns it for its whole lifetime and is the sole writer of
its events; the outbox's monotonic id then preserves that order on delivery. This
resolves CARD-001's deferred per-aggregate-ordering precondition for this context.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 5.5** — 1 CRITICAL (crash recovery: per-worker processing list never swept after hard crash → jobs stranded; knownSet blocks re-queue) + 3 important (PAT on disk; no terminal event on hard fail; no DB single-writer backstop). Two highest risks verified CLEAN: cipher format matches CARD-003 byte-for-byte; secret zero-leak structural. → fix.
- **Review 2/3 — 7.0** — critical resolved (shared deadline-ZSET janitor + Lua claim, independent of worker id; DB ErrLostClaim guards + UNIQUE(job_id,file_path)). 3 new important: duplicate JobStarted on reclaim re-entry; PAT moved off disk but onto argv (/proc cmdline); shutdown ops unbounded (WithoutCancel). → fix.
- **Review 3/3 — 8.5** — all resolved, crit 0, imp 0. JobStarted exactly-once (pending→running; reclaim = silent resume); PAT in child-process env only (GIT_CONFIG_*); bounded shutdown; owner-fenced ack/nack/heartbeat; IngestionJobFailed metric.
- **Severity gate:** 8.5 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — 12 named tests green (AC-043..048, 051..054, 081, 088), incl. TestSecurity_NoSecretInChunksOrLLMPayloads.
- **Per-aggregate ordering (CARD-001 deferred precondition):** resolved — single-writer-per-job enforced by Redis claim + DB status guards; lapsed-claim re-queue cannot produce a duplicate event series.
- **Token-flow:** platform credentials resolver (token_ref → decrypted PAT, shared key); no cross-context import; secret never in events. Trade-off: cipher format known to two shared-kernel packages.
- **Deferred minors (follow-up):** pin resumed clone to the persisted commit_hash (avoid HEAD drift on reclaim); job_started metric best-effort undercount if crash between commit and observer; downgrade graceful-shutdown in-flight logs from Error→Info; stale doc comment on Spec.Token. NopIndexer is the CARD-005 seam (no real chunk/embed yet).
- **Note:** internal/observability/collector/collector.go gained Observer.IngestionJobFailed (+ ingestion_jobs_failed_total) — necessary to satisfy the new observer interface method.
