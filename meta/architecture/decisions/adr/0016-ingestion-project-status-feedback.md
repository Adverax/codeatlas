# ADR-0016: Ingestion-to-Project Status Feedback

**Status:** Accepted
**Date:** 2026-06-29
**Deciders:** @roman.miakotin
**Revised:** —

## Context

INV-001 states that a `Project` may only be in the `indexed` state when it has at least one completed `IngestionJob`. AC-086 requires that if the only completed `IngestionJob` for a project is rolled back or deleted, the Project's status reverts from `indexed` to `pending` or `failed`. The `IngestionJob` lifecycle is fully owned by CTX-002 (Ingestion), while `Project.status` is owned by CTX-001 (Project Management).

ADR-0006 established the forward trigger path (CTX-001 → CTX-002 via async events). This decision covers the reverse feedback path: how CTX-002 communicates job completion, partial failure, or failure back to CTX-001. ADR-0011 established the PostgreSQL outbox as the event transport, providing a reusable at-least-once delivery channel for both directions. NFR-007 prohibits CTX-002 from calling CTX-001 directly.

## Decision

We adopt **event_driven_status**: CTX-002 emits `IngestionJobCompleted`, `IngestionJobPartiallyFailed`, and `IngestionJobFailed` events via the outbox transport established in ADR-0011. CTX-001 subscribes to these events and transitions `Project.status` accordingly — to `indexed` on `IngestionJobCompleted`, and to `failed` or `partially_indexed` on the failure variants. When a rolled-back or deleted `IngestionJob` event arrives, CTX-001 applies a compensating transition that reverts `Project.status` to `pending` or `failed`, satisfying INV-001 and AC-086. The status transition is eventually consistent; a brief lag window between job completion and status update is accepted and must be documented.

This reuses the event infrastructure from ADR-0006 and ADR-0011 without adding any new cross-context dependencies, preserving bounded-context autonomy (NFR-007).

## Alternatives Considered

### pull_on_query

CTX-001 derives `Project.status` by querying CTX-002's `IngestionJob` state at read time rather than storing a denormalised status field. The `Project` aggregate itself carries no status; the status is computed on demand from the job record owned by CTX-002.

This approach is always consistent with the job state and eliminates event-ordering concerns for the AC-086 revert case. However, every `Project` read becomes a cross-context call from CTX-001 into CTX-002, coupling CTX-001's read availability to CTX-002's query capacity. If CTX-002 is under load (e.g. ten concurrent ingestion jobs per NFR-008), status reads degrade for all project queries. This also violates NFR-007 if CTX-001 reads CTX-002 internal state directly rather than through a published API. The coupling cost outweighs the consistency benefit.

## Consequences

### Positive

- No new infrastructure: the feedback path reuses the same outbox relay and event subscription model established in ADR-0006 and ADR-0011.
- CTX-001 remains fully decoupled from CTX-002's availability; a CTX-002 slowdown or restart does not affect CTX-001's ability to serve project reads.
- The compensating revert event for AC-086 fits naturally into the event-driven model: a `IngestionJobRolledBack` or `IngestionJobDeleted` event triggers the same subscription and status transition logic.

### Negative

- Eventual consistency: there is a brief window between CTX-002 completing a job and CTX-001 receiving and processing the completion event during which `Project.status` still shows its previous value. This lag must be documented in the user-facing API contract.
- AC-086 revert requires careful idempotent compensation: if `IngestionJobCompleted` is delivered, then `IngestionJobRolledBack` arrives out of order (or duplicated), CTX-001's status machine must handle these sequences correctly without corrupting the Project aggregate.

### Neutral

- `Project.status` is a denormalised read field in CTX-001; its authoritative derivation rule (INV-001) must be captured in invariant tests alongside AC-086 test coverage.
- The at-least-once delivery guarantee of the outbox (ADR-0011) means CTX-001's status transition handler must be idempotent: receiving `IngestionJobCompleted` twice for the same job must not double-transition or corrupt state.
- The observable status-lag window should be surfaced in the UI and API documentation so that users polling project status immediately after triggering ingestion are not misled.

## References

- DEC-016 (resolved by this ADR)
- CTX-001, CTX-002 (integration boundary — reverse direction of ADR-0006)
- INV-001 (Project is `indexed` only with a completed IngestionJob)
- AC-086 (Project.status reverts when completed IngestionJob is rolled back/deleted)
- NFR-007 (bounded-context isolation, AC-083)
- ADR-0006 (project-to-ingestion forward trigger — establishes the customer/supplier relationship this ADR extends in reverse)
- ADR-0011 (event transport — PostgreSQL outbox used for these feedback events)

## History

- 2026-06-29: Created — adopted event-driven status feedback (CTX-002 emits completion/failure events; CTX-001 subscribes) over pull-on-query to preserve bounded-context autonomy and reuse the existing outbox event channel.
