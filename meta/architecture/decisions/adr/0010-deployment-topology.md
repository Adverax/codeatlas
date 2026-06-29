# ADR-0010: Deployment Topology

**Status:** Accepted
**Date:** 2026-06-29
**Deciders:** @roman.miakotin
**Revised:** —

## Context

codeatlas comprises six bounded contexts (CTX-001 through CTX-006) implemented in Go, sharing a PostgreSQL + pgvector datastore and a Redis instance (CON-001). The MVP delivery constraint CON-004 mandates Docker Compose for local development, with Kubernetes deferred to a later stage. NFR-007 requires zero bounded-context violations as measured by import/dependency analysis (AC-083). NFR-008 requires the system to support at least ten concurrent background indexing projects via horizontally scalable workers. NFR-003 requires hybrid retrieval to complete within one second at p95 over 100 000 chunks.

Two structural options exist for the process and deployment boundary: colocating all six contexts inside a single deployable Go binary (modular monolith), or deploying each context as an independent process (service-per-context). The choice determines how cross-context integration, schema ownership, worker scaling, and local development complexity are managed in the MVP.

This is the keystone topology decision. ADR-0007, ADR-0011, ADR-0009, and ADR-0015 each constrain or are constrained by the choice made here.

## Decision

We adopt a **modular monolith**: one deployable Go binary containing all six bounded contexts as internal Go modules, backed by a single shared PostgreSQL + pgvector schema. Bounded-context isolation required by NFR-007 is enforced through static import-guard analysis integrated into CI (AC-083), not through process boundaries. Ingestion workers run as goroutines or a worker subcommand of the same binary, with multiple binary replicas satisfying the NFR-008 horizontal-scaling requirement. The Docker Compose environment runs one application container, one PostgreSQL container, one Redis container, and an outbox relay (ADR-0011) — no additional broker process.

This satisfies CON-004 (Docker Compose footprint), delivers the lowest possible latency for the shared-database chunk access established in ADR-0007, provides a single migration and transaction surface, and defers service-extraction complexity to a post-MVP stage once context boundaries and traffic profiles are understood from production data.

## Alternatives Considered

### service_per_context

Each context runs as a separate process with its own deployment lifecycle and, optionally, its own database schema. Cross-context integration happens exclusively over the network (domain events and sync APIs).

This option provides the strongest NFR-007 isolation guarantee and enables independent per-context scaling. However, it carries prohibitive operational overhead for an MVP constrained to Docker Compose (CON-004): every inter-context call becomes a network hop, the shared pgvector ANN index cannot be queried in a single SQL round-trip from CTX-003, jeopardising the NFR-003 ≤1 s retrieval budget. Distributed transaction and cross-service consistency work would be needed from day one, adding significant scope that CON-004 and MVP delivery timelines do not permit. This option is deferred, not rejected; revisit after MVP with real traffic data.

## Consequences

### Positive

- Lowest operational footprint for MVP: single binary, single migration surface, Docker Compose with three or four containers satisfies CON-004.
- Zero network latency for chunk reads: CTX-003 and CTX-004 query pgvector directly in the same process (ADR-0007).
- NFR-007 is still achievable: import-guard analysis (AC-083) enforces context boundaries at compile time without requiring process isolation.
- Single ACID transaction surface simplifies outbox relay design (ADR-0011) and snapshot management (CTX-002).

### Negative

- Horizontal worker scaling (NFR-008) is achieved by running additional replicas of the same binary, not by scaling only the ingestion subsystem; over-provisioning of the query path is unavoidable under high ingestion load.
- A shared schema weakens physical data-ownership isolation between contexts; schema coupling between CTX-002 and CTX-003/CTX-004 is explicitly accepted (see ADR-0007).
- Independent deployment of a single hot context (e.g. retrieval under peak Q&A load) is not possible without extracting it into a separate service post-MVP.

### Neutral

- Import-guard tooling implementing AC-083 must be integrated into the CI pipeline from the outset.
- Service extraction remains a valid post-MVP path; bounded-context Go package structure must be maintained rigorously so that future extraction is mechanical rather than a rewrite.
- Worker subcommand pattern (`./codeatlas worker`) enables running ingestion replicas independently of the API server even within the monolith binary.

## References

- DEC-010 (resolved by this ADR)
- CTX-001, CTX-002, CTX-003, CTX-004, CTX-005, CTX-006 (all contexts affected)
- CON-001 (backend stack: Go, PostgreSQL + pgvector, Redis)
- CON-004 (Docker Compose constraint)
- NFR-003 (retrieval latency ≤1 s)
- NFR-007 (bounded-context isolation, AC-083)
- NFR-008 (≥10 concurrent indexing projects)
- ADR-0007 (chunk read access — shared_db; depends on this ADR)
- ADR-0011 (event transport — postgres_outbox; depends on this ADR)

## History

- 2026-06-29: Created — adopted modular monolith over service-per-context to minimise MVP operational complexity while preserving the option to extract services post-MVP.
