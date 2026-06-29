# ADR-0013: Hybrid Search Backend

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

FR-011 requires hybrid search combining dense-vector (semantic) retrieval with keyword (BM25-style) retrieval, with a configurable scoring formula that increases keyword weight for exact-identifier queries (AC-031, AC-032). NFR-003 mandates that this combined retrieval completes at p95 ≤ 1 s over a project with up to 100k chunks. The result feeds directly into the reranking phase (FR-012) and must satisfy the overall answer latency budget (NFR-002, ≤10 s).

CON-001 mandates the backend stack: Go, PostgreSQL with pgvector, Redis. CON-004 constrains the MVP deployment footprint to Docker Compose, strongly discouraging additional infrastructure containers beyond those already required. The vector side of retrieval is naturally served by pgvector; the open question is whether the keyword side is also served by PostgreSQL's native full-text search (FTS) machinery or by a dedicated search engine (Elasticsearch, OpenSearch, Tantivy).

The decision also affects ADR-0007 (how CTX-003 accesses chunk data): the `shared_db` approach that is likely chosen for ADR-0007 makes PostgreSQL-resident indexes trivially accessible within a single SQL query.

## Decision

We adopt **postgres_native_hybrid**: keyword search via PostgreSQL FTS (tsvector columns with GIN indexes and ts_rank / BM25-extension scoring) and vector search via pgvector HNSW indexes. Both indexes reside in the same PostgreSQL database. The FR-011 hybrid scoring formula combines keyword and vector scores in a single SQL round trip, keeping retrieval within the NFR-003 p95 ≤ 1 s budget without the cross-store fan-out overhead of a two-datastore design.

This satisfies CON-001 and CON-004 (no additional container), makes the shared-DB chunk access pattern (ADR-0007) naturally efficient, and avoids the dual-write consistency problem that would arise if a separate search engine held its own copy of chunk content.

## Alternatives considered

### dedicated_search_engine
Run a dedicated BM25 engine (Elasticsearch, OpenSearch, or embedded Tantivy) for keyword retrieval alongside pgvector for vector retrieval, merging results in the application layer. This would provide best-in-class keyword relevance and better identifier tokenisation for AC-031/AC-032. However, it introduces a second datastore that must be kept consistent with the chunk lifecycle (re-indexing, deletion, snapshot pruning), adds a Docker Compose service that contradicts CON-004's minimal footprint, and risks missing the NFR-003 budget when the application must fan out to two stores and merge asynchronously before returning a result. The operational complexity is not justified at the 100k-chunk scale targeted by MVP.

## Consequences

### Positive
- No additional container or datastore beyond what CON-001 and CON-004 already require; Docker Compose complexity stays minimal.
- Single SQL round trip for hybrid retrieval makes the NFR-003 ≤1 s p95 budget achievable without cross-store fan-out.
- Chunk consistency is automatic: a chunk upsert/delete in PostgreSQL is immediately reflected in both GIN and HNSW indexes; no dual-write synchronisation needed.
- Trivially compatible with the shared-DB chunk access model (ADR-0007); CTX-003 executes hybrid queries directly against the shared schema.

### Negative
- PostgreSQL FTS BM25 quality and identifier tokenisation are weaker than a dedicated search engine; AC-031/AC-032 (exact function name and SQL table name matching) must be tuned carefully against the GIN index.
- HNSW index build time and memory grow significantly at 100k+ chunks per project; this is a known watch item as project sizes increase beyond the MVP target. A future migration to IVFFlat or an approximate-index strategy may be needed.

### Neutral
- The chunk table requires tsvector generated columns (or trigger-maintained) and a GIN index alongside the pgvector embedding column; schema migrations must maintain both.
- The FR-011 scoring formula (keyword_weight, vector_weight, identifier-query boost) is implemented in SQL and must be validated against AC-030, AC-031, AC-032 benchmarks.
- The reranker (ADR-0004) sits on top of this retrieval layer; the quality floor it receives is determined by the PostgreSQL hybrid scoring quality.

## References

- DEC-013 (resolved by this ADR)
- NFR-003 (retrieval latency budget — p95 ≤ 1 s)
- FR-011 (hybrid retrieval with configurable scoring)
- CON-001 (mandated backend stack: PostgreSQL + pgvector)
- CON-004 (Docker Compose MVP footprint constraint)
- AC-030, AC-031, AC-032 (retrieval accuracy acceptance criteria)
- ADR-0007 (shared-DB chunk access — enables single-SQL hybrid queries)
- ADR-0004 (reranker layer that consumes hybrid retrieval output)

## History

- 2026-06-29: Created — resolves DEC-013; selects PostgreSQL FTS + pgvector HNSW as the unified hybrid search backend to satisfy NFR-003 within CON-001/CON-004 constraints.
