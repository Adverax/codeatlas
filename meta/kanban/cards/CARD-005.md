# CARD-005: Chunking & embeddings (text-level) + chunk store

**Status:** in_progress
**Priority:** P1
**Category:** feature
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/005-chunking-embeddings-text
**Worktree:** ../codeatlas-card-005
**Source:** meta/architecture/handoff.md#increment-1
**Depends on:** CARD-004
**Review score:** —
**Started:** 2026-06-29T17:10:55Z
**Closed:** —
**Actual:** —
**Merge commit:** —
**Blocked by:** —

## What to implement

Implement text-level chunking (Level 1) in the Parser & Chunker (`internal/ingestion/parse/**.go`, COMP-012). For all files — regardless of language — the chunker splits content into chunks of ≤512 tokens with configurable overlap. Each chunk must carry `file_path` and `line_range`. For Markdown, use heading-path metadata; for SQL, include migration-order metadata. For unsupported languages (e.g. Python), fall back to plain text splitting. Binary and empty files are already skipped by COMP-010/COMP-011.

The Embedding Generator ACL (`internal/ingestion/embed/**.go`, COMP-013) is the adapter over EXT-003 (embedding model API). Calls must be batched to respect API rate limits. For each chunk, compute `content_hash = SHA-256(chunk_text + chunk_type + symbol_name)` before calling the API. Before calling the embedding model, look up the hash in the chunk store — if an existing active chunk with the same hash exists for the project, reuse it (no API call, set `embedding_reused=true`). This is the dedup/reuse invariant (ADR-0005, INV-007).

The Chunk & Snapshot Repository (`internal/ingestion/store/**.go`, COMP-014) persists chunks and their vector embeddings to PostgreSQL/pgvector. A `Snapshot` represents one completed index of a repository at a given commit. Chunks belong to a snapshot. The store must support: insert new chunk+embedding, look up by content_hash, mark snapshot as active/archived, and query chunks by snapshot_id.

On completion of all files, call `CompleteIngestion` which creates the snapshot record, links all chunks to it, and emits `IngestionJobCompleted` with a non-null `snapshot_id` (INV-005). Every chunk in the completed snapshot must have exactly one embedding record (INV-006).

## Acceptance criteria

### FR-003

**AC-008**
- Given: a repository containing README.md, docs/adr/001-postgres.md, openapi.yaml, and a SQL migration
- When: an IngestionJob runs for that repository
- Then: FileIndexed events emitted for each; chunks created with heading-path metadata for Markdown and migration-order metadata for SQL
- Test: `TestIngestion_IndexesDocumentationTypes`

**AC-009**
- Given: a .docx binary file in the repository root
- When: the IngestionJob encounters it
- Then: FileSkipped emitted with skip_reason=binary; no chunk created
- Test: `TestIngestion_SkipsBinaryDocFiles`

**AC-010**
- Given: a Markdown file with a malformed YAML front-matter block
- When: the IngestionJob parses it
- Then: FileFailed emitted with parser=markdown and a descriptive error_message; pipeline continues to next file
- Test: `TestIngestion_HandlesMalformedMarkdownGracefully`

### FR-004

**AC-011**
- Given: a Python file (unsupported for AST) with 500 lines
- When: the IngestionJob processes it
- Then: FileIndexed emitted; file split into ≥1 text chunks each ≤512 tokens; chunks carry file_path and line_range
- Test: `TestIngestion_Level1TextChunkingForUnsupportedLanguage`

**AC-012**
- Given: an empty source file (0 bytes)
- When: the IngestionJob encounters it
- Then: FileSkipped emitted with skip_reason=empty; no chunk created
- Test: `TestIngestion_SkipsEmptyFiles`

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

- **FR:** FR-003, FR-004, FR-017
- **NFR:** NFR-006
- **ADR:** ADR-0005
- **Components:** COMP-012 — Parser & Chunker (text-level), COMP-013 — Embedding Generator / ACL, COMP-014 — Chunk & Snapshot Repository
- **Trace:** meta/architecture/trace.yml

## Worktree notes

### Implementation (text-level chunking + embeddings + chunk store)

Filled the `internal/ingestion/job.Indexer` seam (CARD-004's NopIndexer) with a real
chunk→embed→store pipeline. All work stays inside CTX-002 + internal/platform +
internal/observability (NFR-007 / `make archcheck` passes).

- **Domain — `internal/ingestion/chunk`** (AGG-003): pure Chunk aggregate.
  `content_hash = SHA-256(content + chunk_type + symbol_name)` (ADR-0005). `Embed`
  enforces INV-006 (exactly one, non-empty embedding); `Set` enforces INV-007 (no
  duplicate content_hash). Property tests for INV-006 and INV-007.
- **Parser & Chunker — `internal/ingestion/parse`** (COMP-012, FR-003/004): Markdown
  by section preserving the heading path ("README.md > Getting Started > Database
  Setup"), YAML front-matter validated (malformed → parser=markdown error, AC-010);
  SQL text-level with migration-order metadata; everything else (Go/Java/Python/…)
  via the ≤512-token bounded splitter with token overlap. Tests cover heading-path,
  size/overlap/boundary (AC-011), SQL order (AC-008 metadata), empty/whitespace.
- **Embedding Generator — `internal/ingestion/embed`** (COMP-013, EXT-003): `Provider`
  port + OpenAI-compatible REST adapter; `Generator` does per-chunk reuse via a
  `Lookup` port (content_hash hit → no EXT-003 call), batched calls under a
  concurrency cap (errgroup), per-call timeouts, bounded retries with backoff+jitter,
  4xx→non-retryable. `HashEmbedder` is a deterministic local fallback for dev/tests.
  Tests: reuse (0 calls), partial reuse, dedup, retry/exhaust/non-retryable, batch
  size, cancellation.
- **Chunk & Snapshot Repository — `internal/ingestion/store`** (COMP-014): pgx adapter.
  Content-addressed `ingestion_chunks` with `UNIQUE(project_id, content_hash)` (INV-007)
  and inline NOT NULL `vector(1536)` (INV-006); `ingestion_chunk_members(job_id,
  chunk_id)` links chunks to a job's snapshot (snapshot.job_id), so reuse links the
  existing row instead of copying it. Upsert returns created-vs-reused. Integration
  test (`integration` tag) stores a chunk+embedding in pgvector and reads it back,
  asserting reuse + zero-duplicate + INV-006 audit.
- **Migration `0005_chunks`** (up/down): chunks + members tables, `(project_id,
  content_hash)` lookup index, and an **HNSW** index `vector_cosine_ops` on the
  embedding (ADR-0013) for CARD-006 vector search. FTS/hybrid tuning left to CARD-008.
- **Indexer — `internal/ingestion/index`** implements `job.Indexer`: chunk → dedup
  (chunk.Set) → embed/reuse → persist, mapping failures to FileFailed parser labels
  (markdown/sql/text for parse, **embedding** for EXT-003 — AC-048, store for persist).
  Wired in `app/worker` replacing `NopIndexer`; REST provider from new
  `config.EmbeddingConfig`, local HashEmbedder when `CODEATLAS_EMBEDDING_ENDPOINT`
  unset. Orchestrator's per-file isolation + secret-gate (INV-008) left intact.
  Tests: AC-049 reuse, AC-050 regenerate, AC-082/NFR-006 idempotent reindex (0 new
  chunks, 0 EXT-003 calls), every-chunk-one-embedding, AC-010, AC-048.

Reuse model note: chunks are content-addressed per project; a re-index of the same
commit produces a new job_id whose members point at the existing chunk rows — zero new
chunk rows and zero new embedding calls (NFR-006). "Chunks in snapshot S" =
members WHERE job_id = S.job_id.

### Results
- `go build ./...` and `go build -tags=integration ./...`: OK
- `go test ./...`: 24 packages OK (unit + property; infra-free, provider+store faked)
- `go test -race ./internal/ingestion/...`: clean
- `go vet ./...`: clean
- `make archcheck` (cmd/archcheck): OK — no cross-context import violations
- Integration-tagged tests compile and skip without `CODEATLAS_DB_DSN`.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 8.0** — 2 important: embedding dimension not validated vs vector(1536) (non-1536 model → cryptic per-chunk DB failure); per-file chunks in N separate txs → orphan members on mid-file failure. Verified clean: no chunk-without-embedding, reuse per-project, secret gate preserved, NFR-006 idempotency. → fix.
- **Review 2/3 — 9.0** — both resolved, crit 0, imp 0. Dimension fail-fast NonRetryableError (all paths); single-tx-per-file SaveChunks (atomic rollback, no orphans); content_hash NUL-delimited.
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC name alignment:** the card's planned `Test:` names were aligned to real tests (4 renames of 1:1 matches + 2 added: IndexesDocumentationTypes, SkipsBinaryDocFiles incl. a defensive NUL-byte guard in the chunker).
- **AC gate:** PASS — 9 named tests green (AC-008..012, 048..050, 082/NFR-006, 089; INV-006/007 property tests).
- **Deferred minors (follow-up):** validate Embedding.CallTimeout>0 in config.Validate; dedup SaveChunk vs SaveChunks SQL (delete or delegate); revisit per-file tx lock-hold for files with thousands of chunks.
