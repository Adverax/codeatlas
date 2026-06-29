# ADR-0011: Event Transport

**Status:** Accepted
**Date:** 2026-06-29
**Deciders:** @roman.miakotin
**Revised:** —

## Context

ADR-0006 established that CTX-001 triggers ingestion in CTX-002 via async domain events. CON-001 leaves the concrete transport open: "NATS or PostgreSQL outbox pattern for background job queuing." A transport decision is now required that specifies delivery semantics, ordering guarantees, and operational dependencies for all cross-context domain events: `RepositoryConnected`, `ReindexTriggered`, status feedback events (ADR-0016), and the telemetry stream consumed by CTX-006 (Platform Observability).

NFR-008 requires the system to support at least ten concurrent indexing projects, and NFR-009 requires 100% of pipeline events to produce structured log entries and metrics. CON-004 constrains the MVP to Docker Compose, favouring minimal infrastructure footprint. ADR-0010 establishes a modular monolith with a shared PostgreSQL instance already present in every deployment.

The transport must provide at-least-once delivery, per-aggregate event ordering, and atomic event publication with aggregate state changes to avoid the dual-write problem inherent in two-phase commit across a database and a separate broker.

## Decision

We adopt **postgres_outbox**: producers write event records to a dedicated outbox table inside the same ACID transaction that persists the aggregate state change. A relay process polls the outbox and dispatches events to in-process subscribers. Per-aggregate ordering is maintained via a monotonic sequence column on the outbox table. Delivery is at-least-once; all consumers must be idempotent. CTX-006 multi-subscriber fan-out is implemented via custom subject routing in the relay, dispatching each event to all registered subscriber callbacks.

This eliminates the dual-write risk entirely, requires zero additional infrastructure beyond the PostgreSQL instance mandated by CON-001, and aligns naturally with the modular monolith topology established in ADR-0010.

## Alternatives Considered

### nats_jetstream

A NATS/JetStream broker carries domain events as subjects with durable consumers. Producers publish after committing local state; consumers receive events with native at-least-once delivery and built-in fan-out.

NATS/JetStream provides lower delivery latency and native multi-subscriber pub/sub without custom routing. However, publishing after a separate database commit introduces a dual-write window: if the process crashes between commit and publish, the event is lost and the aggregate state and the broker diverge. Resolving this requires an outbox-style recovery mechanism alongside NATS anyway. Additionally, NATS is an extra container in Docker Compose that is not strictly required by CON-001 when an outbox suffices. The added operational surface is not justified at MVP scale.

## Consequences

### Positive

- Atomic event publication: the outbox record and the aggregate state change commit in one ACID transaction; no event can be lost due to a crash between the two operations.
- Zero infrastructure additions beyond mandated PostgreSQL (CON-001, CON-004).
- Consistent with and enables the modular monolith relay pattern (ADR-0010); the relay is a lightweight goroutine or separate binary subcommand.

### Negative

- Outbox poll interval (typically 100–500 ms) adds delivery latency between event production and consumer execution; this is acceptable for ingestion triggers and status feedback but must be documented as an eventual-delivery guarantee.
- The relay is a single-threaded bottleneck for event throughput at high volume; if overall event rate exceeds relay capacity, backpressure accumulates in the outbox table.
- CTX-006 multi-subscriber fan-out requires explicit subscription routing in the relay implementation rather than the broker-native topic model.

### Neutral

- All event consumers must implement idempotent processing; duplicate delivery on relay restart is expected and not an error condition.
- The outbox table is owned by the producing context's schema partition; the relay must be granted read access across partitions or a central outbox table is used — this schema decision is an implementation detail, not an architectural one.
- Post-MVP: if event throughput demands it, a migration to NATS/JetStream as the dispatch layer (with the outbox retained as the transactional write buffer) is a viable evolution path that does not require changing consumer interfaces.

## References

- DEC-011 (resolved by this ADR)
- CTX-001, CTX-002, CTX-006 (primary event producers and consumers)
- CON-001 (PostgreSQL + NATS or outbox pattern mandated)
- CON-004 (Docker Compose footprint constraint)
- NFR-008 (≥10 concurrent projects, AC-084)
- NFR-009 (100% pipeline event observability, AC-085)
- ADR-0006 (project-to-ingestion trigger — establishes the event integration pattern this ADR implements)
- ADR-0010 (deployment topology — modular monolith; outbox relay is co-located in the binary)
- ADR-0016 (ingestion-to-project status feedback — uses this transport for reverse events)

## History

- 2026-06-29: Created — adopted PostgreSQL outbox over NATS/JetStream to eliminate dual-write risk and remove the need for an additional broker container in the MVP Docker Compose environment.
