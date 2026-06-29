# ADR-0018: Snapshot Storage and Retention

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

The ingestion pipeline produces snapshots — versioned sets of chunks and embeddings derived from a repository at a specific commit (AGG-003). Incremental reindex (FR-014) requires access to at least the prior snapshot to compute the file delta. AC-075 (FR-025) requires that citation viewing shows cached chunk content even for files deleted from the repository after indexing — this means chunk text must be retained independently of the live repository state.

EXT-005 (S3-compatible object storage) is listed as optional infrastructure in CON-004: its absence must be tolerated. When present, EXT-005 is a natural candidate for storing raw repository archives (to skip re-cloning on reindex) or for serving as the authoritative store for snapshot content.

The design tension is whether PostgreSQL or EXT-005 is the authoritative source for chunk text. Making EXT-005 authoritative would reduce DB size for large multi-snapshot projects, but would introduce a mandatory dependency on optional infrastructure. Making PostgreSQL authoritative keeps the system consistent and self-contained, with EXT-005 playing only a caching role.

The retention model (how many prior snapshots to keep) must balance the cost of growing DB storage against the need to serve citation queries and support incremental reindex. CTX-002 already has stale-chunk pruning logic (referenced as CTX-002 in the architecture) triggered by CMD-014.

## Decision

We adopt **db_authoritative_optional_cache**: chunk text and all metadata required for citation viewing (AC-075) are stored in PostgreSQL as the authoritative record. EXT-005, when present, is used only as a cache for raw repository archives to avoid redundant git-clone operations on reindex; it is never the authoritative source for chunk content. Retention policy: the active snapshot plus a bounded number of prior snapshots are kept; older snapshots are pruned by CMD-014 in coordination with the CTX-002 stale-chunk pruning logic.

This ensures AC-075 is satisfiable regardless of EXT-005 availability (it remains optional per CON-004), and keeps retrieval data in a single consistency domain (PostgreSQL), simplifying the retrieval path for ADR-0013 (hybrid search) and citation rendering.

## Alternatives considered

### object_store_authoritative
Treat EXT-005 as the authoritative store for snapshot archives and possibly chunk blobs; PostgreSQL holds only references (identifiers and metadata). This reduces bulk storage in PostgreSQL for large, long-retained projects and cleanly separates cold snapshot data from hot retrieval indexes. However, it makes EXT-005 mandatory for any deployment that needs to serve AC-075 citation queries or run incremental reindex — directly contradicting EXT-005's "optional / tolerated absence" modelling and the CON-004 minimal footprint constraint. It also introduces a fetch hop on every citation render, adding latency and a new failure mode to the retrieval path.

## Consequences

### Positive
- AC-075 (deleted-file citation from cached snapshot) is always satisfiable from PostgreSQL alone; EXT-005 absence does not degrade the user-facing feature set.
- Single consistency domain for all retrieval data: chunk upserts, deletes, and snapshot promotions are atomic within PostgreSQL transactions — no cross-store synchronisation required.
- Incremental reindex (FR-014) delta computation reads the prior snapshot's chunk table directly within the same database, with no network round trip to an external store.
- EXT-005 archive caching (when present) reduces git-clone time for large repositories on reindex, improving NFR-001 performance without becoming a hard dependency.

### Negative
- Retaining full chunk text across multiple snapshots grows PostgreSQL storage proportionally with project count, snapshot depth, and average chunk size; a bounded retention policy (prune after N snapshots) is mandatory from day one, not optional.
- The retention/prune policy (CMD-014) must be carefully integrated with CTX-002 stale-chunk pruning to avoid orphaning chunks that are still referenced by active snapshots or in-flight citation queries.

### Neutral
- The retention bound (N prior snapshots) is a configurable operational parameter; the default must balance storage cost against the incremental-reindex benefit of keeping at least one prior snapshot.
- EXT-005 archive caching requires a cache-invalidation and eviction strategy (e.g. TTL on archived clone tarballs) even though it is not authoritative.
- Storage growth monitoring for the chunk table must be part of NFR-009 observability.

## References

- DEC-018 (resolved by this ADR)
- EXT-005 (S3-compatible object storage — optional cache role)
- CON-004 (optional S3 storage; Docker Compose minimal footprint)
- FR-014 (incremental reindex — prior snapshot required)
- FR-025, AC-075 (citation viewing of deleted-file content — requires retained chunk text)
- AGG-003 (Chunk aggregate — carries chunk_text and snapshot_id)
- CMD-014 (snapshot pruning command)
- ADR-0010 (snapshot data model — defines snapshot structure and retention hooks)
- ADR-0013 (hybrid search backend — retrieves chunk content from PostgreSQL)
- ADR-0015 (ingestion worker scaling — writes chunks to PostgreSQL during job execution)

## History

- 2026-06-29: Created — resolves DEC-018; establishes PostgreSQL as the authoritative chunk store with a bounded retention policy, treating EXT-005 as an optional clone cache only.
