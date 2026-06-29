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

—
