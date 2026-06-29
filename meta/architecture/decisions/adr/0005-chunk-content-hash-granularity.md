# ADR-0005: Chunk content_hash Granularity

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

The Chunk aggregate (AGG-003) carries a `content_hash` field that drives deduplication during incremental re-indexing (POL-004, INV-007). When a reindex runs (FR-014), the pipeline compares stored hashes against freshly computed ones; if a hash is unchanged, the existing embedding is reused without calling EXT-003 (FR-017, AC-049, AC-050). This is a cost-control and correctness mechanism: redundant embedding API calls are avoided and duplicate vector entries are prevented (NFR-006).

The core ambiguity is the hash domain. A file-level hash (`hash(file_content)`) treats the entire file as the unit of change — cheap to compute, but coarse. A chunk-level hash (`hash(chunk_text + chunk_type + symbol_name)`) treats each emitted chunk as the unit of change — precise, but requires N hash comparisons per file. The choice has implications when the chunking strategy itself changes (new parser version, adjusted token size): a file whose raw bytes are unchanged may produce different chunk boundaries under a new strategy, and the chosen hash domain determines whether those chunks are silently reused or correctly re-embedded.

The spec §11.2 specifies "reuse embedding when a chunk's content_hash is unchanged", which implies a per-chunk domain. This aligns with the system's parser flexibility and the invariant that each Chunk in a completed snapshot has exactly one corresponding Embedding (INV-006, INV-007).

## Decision

We adopt `hash_chunk_text`: `content_hash = SHA-256(chunk_text + chunk_type + symbol_name)`. Deduplication operates at the chunk level. During incremental reindex, the pipeline computes a content_hash for each emitted chunk and looks it up against the previous snapshot's chunk table; a match reuses the stored embedding (FR-017, POL-004). A parser or strategy change that produces different chunk boundaries for the same file will generate new hashes and trigger targeted re-embedding of only the affected chunks, leaving unchanged chunks untouched.

This satisfies spec §11.2 literally, upholds INV-007 precisely, and minimises unnecessary EXT-003 calls during partial upgrades (FR-017, NFR-006).

## Alternatives considered

### hash_file_content
`content_hash = SHA-256(raw file bytes)`. Deduplication operates at the file level: if the file is unchanged, all its chunks — regardless of chunking strategy version — are reused. This is simpler (one hash per file, N times fewer comparisons) and survives minor parser refactoring. However, it creates an inconsistency when a strategy upgrade changes chunk boundaries: the file hash still matches, so the old chunk records are reused even though their `start_line`/`end_line` metadata no longer matches what the new parser would produce. Correcting this requires an out-of-band `strategy_version` column and a full re-embed on every strategy bump, negating the incremental benefit. It also contradicts spec §11.2, which anchors reuse on the chunk's content, not the file's.

## Consequences

### Positive
- Incremental re-embedding is precise: a parser or token-size change re-embeds only the chunks whose text actually changed, not entire files.
- Satisfies spec §11.2 and INV-007 directly, without requiring auxiliary version columns.
- AC-049 (embedding_reused=true) and AC-050 (re-embed on hash change) are straightforward to implement and test against individual chunks.
- Reduces unnecessary EXT-003 calls during partial strategy upgrades (NFR-006, cost efficiency).

### Negative
- Per-file delta computation in POL-004 must compare N chunk hashes rather than one file hash; for large files producing many chunks this is more I/O-intensive.
- The chunk hash is derived from post-chunking text, so it cannot short-circuit the chunking phase itself — files must be parsed and chunked before any deduplication lookup.

### Neutral
- The chunk table must have an index on `(project_id, snapshot_id, content_hash)` to make lookups efficient during ingestion.
- ADR-0015 (ingestion worker scaling) must account for concurrent chunk-hash lookups under parallel embedding batches.
- ADR-0010 (snapshot data model) must ensure prior-snapshot chunks are accessible for hash comparison during the delta phase.

## References

- DEC-005 (resolved by this ADR)
- AGG-003 (Chunk aggregate owning content_hash)
- INV-007 (deduplication invariant)
- INV-006 (each Chunk has exactly one Embedding)
- POL-004 (delta policy — reuse unchanged embeddings)
- FR-017 (embedding reuse requirement)
- NFR-006 (zero duplicate chunks on reindex)
- AC-049, AC-050 (embedding reuse and regeneration acceptance criteria)
- ADR-0010 (snapshot data model — provides prior chunks for hash comparison)
- ADR-0015 (ingestion worker scaling — parallel chunk-hash lookups)

## History

- 2026-06-29: Created — resolves DEC-005; establishes per-chunk SHA-256 hash granularity consistent with spec §11.2 and INV-007.
