# CARD-004: Ingestion pipeline core

**Status:** ready
**Priority:** P1
**Category:** enabler
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/004-ingestion-pipeline-core
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-1
**Depends on:** CARD-001, CARD-003
**Review score:** —
**Started:** —
**Closed:** —
**Actual:** —
**Merge commit:** —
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

—
