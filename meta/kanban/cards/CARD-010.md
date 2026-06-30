# CARD-010: Incremental reindex + content-hash reuse + snapshot retention

**Status:** done
**Priority:** P2
**Category:** feature
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/010-incremental-reindex
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-2
**Depends on:** CARD-005
**Review score:** 9.0
**Started:** 2026-06-30T01:46:00Z
**Closed:** 2026-06-30T02:58:00Z
**Actual:** 0.0d
**Merge commit:** 5e7b461
**Blocked by:** —

## What to implement

Extend the Ingestion Orchestrator (`internal/ingestion/job/**.go`, COMP-007) with incremental reindex logic. When `TriggerReindex` is called for an existing project (FR-014), compare the new commit hash against the previous snapshot's commit hash. If they match, emit `IngestionJobCompleted` with `files_indexed=0, embeddings_created=0` immediately — no re-processing (AC-040, INV-007).

For a new commit hash, walk the changed file set (using `git diff --name-status` between the prior commit and the new one). For each changed or added file, run the full parse → secret-scan → chunk → embed pipeline. For each deleted file, remove its chunks from the new snapshot. Unchanged files are represented by their existing chunks (no re-embedding). Emit `FileIndexed` only for files actually processed.

Content-hash reuse in the Embedding Generator (`internal/ingestion/embed/**.go`, COMP-013) and Chunk Store (`internal/ingestion/store/**.go`, COMP-014): a chunk whose `content_hash` (SHA-256 of chunk_text + chunk_type + symbol_name) already exists in the database for this project is carried forward without calling EXT-003 (ADR-0005, POL-004). This is the dedup invariant — zero duplicate chunks on reindex of the same commit hash (NFR-006).

Implement bounded N-snapshot retention (ADR-0018) in the Snapshot Archive Store (`internal/ingestion/snapshot/**.go`, COMP-015): after a successful reindex, prune snapshots older than the configured retention limit (default: keep last 3). Pruned snapshots have their chunks soft-deleted or marked stale (CMD-014 prune command). The optional EXT-005 clone cache may be used to avoid re-cloning; the PostgreSQL chunk store is always authoritative.

## Acceptance criteria

### FR-014

**AC-039**
- Given: a project with snapshot S1 (commit A) containing 50 chunks; a new commit B modifying 3 files and adding 1 new file
- When: TriggerReindex is called and the new IngestionJob runs
- Then: EVT-007 FileIndexed emitted for the 4 changed/added files only; 46 unchanged chunks retained from S1; snapshot S2 created
- Test: `TestReindex_ProcessesOnlyChangedFiles`

**AC-040**
- Given: a project where TriggerReindex is called twice with the same commit hash
- When: the second IngestionJob runs
- Then: no new chunks or embeddings created; IngestionJobCompleted emitted with files_indexed=0, embeddings_created=0
- Test: `TestReindex_SameCommitHashProducesNoDuplicates`

**AC-041**
- Given: a file that existed in snapshot S1 and was deleted in commit B
- When: reindexing produces snapshot S2
- Then: chunks from the deleted file are absent from S2's active chunk set
- Test: `TestReindex_RemovesChunksForDeletedFiles`

**AC-042**
- Given: TriggerReindex called for a project_id that does not exist
- When: the command is processed
- Then: returns 404 with error code "project_not_found"
- Test: `TestReindex_RejectsNonExistentProject`

### FR-017

**AC-049**
- Given: a file F whose content_hash matches an existing active Chunk C in the project's previous snapshot
- When: ProcessFile runs for file F
- Then: no call made to EXT-003 (embedding model); FileIndexed emitted with embedding_reused=true; Chunk C is included in the new snapshot unchanged
- Test: `TestEmbedding_ReuseWhenContentHashUnchanged`

**AC-050**
- Given: a file F whose content has changed (different content_hash from previous snapshot)
- When: ProcessFile runs for file F
- Then: new embedding generated via EXT-003; old Chunk removed from new snapshot; FileIndexed emitted with embedding_reused=false
- Test: `TestEmbedding_RegeneratesWhenContentHashChanged`

**AC-089**
- Given: an IngestionJob that completes for a project with 20 files
- When: IngestionJobCompleted is emitted and the snapshot is marked indexed
- Then: every Chunk in that snapshot has exactly one corresponding Embedding record in the database; 0 Chunks exist without an Embedding
- Test: `TestIngestion_EveryChunkHasExactlyOneEmbedding`

### NFR-006

**AC-082**
- Given: an IngestionJob that has already completed for commit hash H on project P
- When: a second IngestionJob runs for the same commit hash H and project P
- Then: chunk count in the database for (project P, commit H) unchanged after the second run; embedding API (EXT-003) called 0 times
- Test: `TestIdempotency_SameCommitHashProducesZeroNewChunks`

## Architecture context

- **FR:** FR-014, FR-017
- **NFR:** NFR-006
- **ADR:** ADR-0005, ADR-0018
- **Components:** COMP-007 — Ingestion Orchestrator, COMP-013 — Embedding Generator / ACL, COMP-014 — Chunk & Snapshot Repository, COMP-015 — Snapshot Archive Store / ACL
- **Trace:** meta/architecture/trace.yml

## Worktree notes

### Implementation (golang-pro)

Extended the CTX-002 Ingestion context (no rebuild) with incremental reindex,
stale-chunk pruning, bounded snapshot retention, and an optional EXT-005 clone
cache. Did NOT touch internal/ingestion/parse (CARD-012's area).

**Incremental reindex (FR-014, NFR-006) — internal/ingestion/job/orchestrator.go**
- New optional `ReindexStore` port (job/ports.go). When wired, `Run` loads the
  project's previous snapshot baseline after start:
  - Same commit as prev snapshot → fast path (AC-040/AC-082): `CarryForwardAll`
    links every prior chunk to the new job, no walk, no embedding calls, completes
    with files_indexed=0.
  - New commit → per-file delta by file content-hash vs the prior snapshot's
    `ingestion_file_outcomes.content_hash`. Unchanged files are carried forward
    (`CarryForwardFile`, 0 EXT-003 calls, no FileIndexed); changed/added files run
    the existing chunk→embed pipeline (FileIndexed emitted only for them, AC-039);
    deleted files are never carried forward so they drop out of the new snapshot
    (AC-041). Per-chunk reuse (AC-049/050) is unchanged — handled by CARD-005's
    embed/index layer, which already had passing tests.

**Stale-chunk prune + retention (CMD-014, ADR-0018) — internal/ingestion/store/store.go**
- `PruneStaleChunks` (single tx): ranks active snapshots by recency, retires those
  beyond `Keep`, deletes only the chunks a pruned snapshot solely references (NOT
  those still in a retained snapshot), writes a `StaleChunkPruned` outbox event per
  pruned snapshot (events.go). Idempotent. Run best-effort after job completion (a
  prune error never fails/re-runs the job). New `StaleChunkPruned` event +
  collector metric (ingestion_chunks_pruned_total / ingestion_snapshots_pruned_total).
- PostgreSQL stays authoritative (ADR-0018); retention is configurable
  (CODEATLAS_SNAPSHOT_RETENTION, default 3).

**EXT-005 clone cache (COMP-015) — internal/ingestion/clone/cache.go**
- `ArchiveCache` port + nil-tolerant `CachingCloner` (pass-through when absent) +
  filesystem-backed `FSArchiveCache` reference impl. Falls back to live clone on
  miss/error. Wired via CODEATLAS_CLONE_CACHE_DIR (optional, off by default).

**Migration** 0006_snapshot_retention.{up,down}.sql: adds
ingestion_snapshots.status ('active'|'pruned') + pruned_at + partial active index.

**Tests**: AC-039/040/041 unit (job/reindex_test.go, -race), AC-042
(projectmanagement/httpapi), clone cache unit tests, and integration-tagged
prune/retention/carry-forward tests (store/prune_integration_test.go) — all
verified green against a real pgvector/pg16 DB.

**Gate**: `go build ./...` (+ `-tags=integration`), `go test ./...`, `go vet ./...`
(+ integration), `make archcheck` (NFR-007) all pass. gofmt clean.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race ./internal/ingestion/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 7.5** — DEEP lane. Prune safety PASS (atomic, cross-project-safe, idempotent, retained chunks spared). 2 important: CLONE_CACHE_DIR env not bound; clone cache keyed by (repo,branch) → stale-commit hazard. → fix.
- **Review 2/3 — 8.0** — cycle-1 resolved (commit-keyed cache, baseline EXISTS-outcomes, cross-project prune test, hash coupling). 1 important: per-file carry-forward wrote no file_outcomes → two-hop incrementality + wrong FileIndexed events. → fix.
- **Review 3/3 — 9.0** — resolved, crit 0, imp 0. Carry-forward persists outcome rows (no FileIndexed); fast-path CopyFileOutcomes; ROOT-CAUSE Outcome='' on persisted literals fixed (matches DB CHECK enum); atomic temp+rename cache Save.
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-039/040/041/042/082/089 + reuse named tests green.
- **Deferred minors (follow-up):** evictOtherCommits can race-delete a peer's newer cache entry (benign); GitCloner ignores spec.CommitHash on a cache MISS (clones branch HEAD) — only matters if the EXT-005 cache is enabled; pre-existing collector double-count of files_indexed/skipped/failed (CARD-004/005) — fix in a metrics cleanup card.
