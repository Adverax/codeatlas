# ADR-0007: Chunk Read Access Across Contexts

**Status:** Accepted
**Date:** 2026-06-29
**Deciders:** @roman.miakotin
**Revised:** —

## Context

CTX-002 (Ingestion) produces Chunk and Embedding records stored in PostgreSQL + pgvector. CTX-003 (Retrieval & Generation) executes hybrid search — dense vector ANN queries via pgvector HNSW plus BM25 keyword queries — against those records on every user question. CTX-004 (Agent Memory) links `AgentMemory` entries to source chunks via citation references (INV-011) and must read chunk metadata for validation.

NFR-003 requires p95 hybrid retrieval latency of ≤1 s over 100 000 chunks. NFR-007 requires zero bounded-context violations by import/dependency analysis (AC-083). CON-001 mandates PostgreSQL + pgvector as the vector store. ADR-0010 establishes a modular monolith in which all contexts share one PostgreSQL schema, making a network-free database path physically available.

Two access patterns are possible: direct SQL queries against the shared schema (shared_db), or an internal read-model API exposed by CTX-002 that CTX-003 and CTX-004 call instead of touching the database directly.

## Decision

We adopt **shared_db**: CTX-003 and CTX-004 read chunks and embeddings directly via the shared PostgreSQL + pgvector schema. pgvector ANN queries (HNSW index) and BM25 keyword queries execute as native SQL within CTX-003, combining both scores in a single round-trip to satisfy NFR-003. Bounded-context isolation is enforced by import-guard analysis (NFR-007, AC-083) at the Go package level, not at the database schema level. The two context-map `shared_db` coupling warnings for CTX-003→CTX-002 and CTX-004→CTX-002 are accepted with a validator override that references this ADR as the rationale. A read-model API extraction is explicitly deferred to the post-MVP service-extraction phase.

## Alternatives Considered

### read_model_api

CTX-002 exposes an internal read-model interface (gRPC or in-process Go interface) for Chunk and Embedding queries. CTX-003 and CTX-004 call this interface and never access the chunks table directly.

This option enforces strict schema isolation: CTX-003 depends on CTX-002's published contract, not its storage representation, making schema evolution safer. However, every hybrid retrieval query would traverse an additional indirection layer on the hot path. The pgvector ANN query is not trivially expressible through a generic API without significant bespoke protocol design; a naive wrapper would still expose SQL-level semantics. Under the modular monolith established by ADR-0010, the extra indirection adds latency without providing process-level isolation. The risk of violating NFR-003 is unacceptable at MVP scale.

## Consequences

### Positive

- Hybrid retrieval (vector ANN + BM25) executes in a single PostgreSQL round-trip, directly satisfying NFR-003 ≤1 s at p95 over 100 000 chunks.
- pgvector HNSW ANN index is used natively; no serialisation, transport, or protocol conversion overhead.
- Trivially consistent with the modular monolith topology (ADR-0010): no additional interface contracts or service boundaries to maintain at MVP.

### Negative

- CTX-003 and CTX-004 are coupled to CTX-002's database schema; a breaking schema change (e.g. column rename, table split) requires coordinated updates across all three context owners.
- Physical database-level isolation between contexts is absent; NFR-007 compliance relies entirely on import-guard tooling (AC-083), which catches code-level imports but not raw SQL coupling.
- Post-MVP service extraction of CTX-003 into an independent process will require a read-model API to be designed and migrated to, adding technical debt.

### Neutral

- The context-map entries for CTX-003→CTX-002 and CTX-004→CTX-002 carry explicit `shared_db` relationship tags; any static context-map validator must be configured to accept these entries when ADR-0007 is cited.
- Schema ownership discipline: CTX-002 owns the `chunks` and `embeddings` tables; CTX-003 and CTX-004 may only read, never write, via this access path.
- Revisit a read-model API when the first post-MVP service extraction is planned (DEC-013 search technology decision may influence the timing).

## References

- DEC-007 (resolved by this ADR)
- CTX-002, CTX-003, CTX-004 (affected contexts)
- NFR-003 (retrieval latency ≤1 s, AC-079)
- NFR-007 (bounded-context isolation, AC-083)
- CON-001 (PostgreSQL + pgvector mandated)
- INV-011 (AgentMemory entries must carry source citations)
- ADR-0010 (deployment topology — modular monolith; this ADR presupposes it)

## History

- 2026-06-29: Created — adopted shared_db access for Chunk reads by CTX-003 and CTX-004 to meet NFR-003 retrieval latency within the modular monolith; deferred read-model API to post-MVP.
