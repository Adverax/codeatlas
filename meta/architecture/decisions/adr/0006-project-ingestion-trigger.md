# ADR-0006: Project-to-Ingestion Trigger

**Status:** Accepted
**Date:** 2026-06-29
**Deciders:** @roman.miakotin
**Revised:** —

## Context

When a Tech Lead connects a repository (FR-001) or triggers a reindex (FR-014), CTX-001 (Project Management) must initiate background indexing work in CTX-002 (Ingestion). FR-015 requires the API to return 202 Accepted immediately, without blocking on ingestion progress (AC-043). NFR-007 prohibits direct cross-context package imports; CTX-001 must not call CTX-002 internals directly. CON-001 mandates either NATS or a PostgreSQL outbox pattern for background job transport, making an asynchronous channel available from day one.

The integration pattern at this boundary — the CTX-001→CTX-002 customer/supplier relationship recorded in the context map — determines coupling, error propagation semantics, and resilience characteristics for the most frequent system entry point.

## Decision

We adopt **async domain events (customer/supplier)**. CTX-001 publishes `RepositoryConnected` and `ReindexTriggered` events via the transport selected in ADR-0011. CTX-002 subscribes to those events and starts an `IngestionJob` independently of CTX-001's request lifecycle. CTX-001 returns HTTP 202 Accepted immediately upon successful event publication, satisfying FR-015 and AC-043. CTX-001 sets the terms of the event payload (project_id, repo_url, exclusion_rules, commit_hash); CTX-002 must honour them, forming the supplier/customer contract.

This preserves bounded-context autonomy (NFR-007), enables natural at-least-once retry semantics on the ingestion side, and avoids coupling CTX-001's availability to CTX-002's ingestion throughput.

## Alternatives Considered

### sync_api_call

CTX-001 calls a CTX-002 internal function or HTTP endpoint to start the `IngestionJob` synchronously after `RepositoryConnected` is emitted, then returns 202 once CTX-002 acknowledges job creation.

This is simpler for MVP in that no event broker is needed solely for the trigger path. However, it introduces a direct call-site dependency from CTX-001 into CTX-002, violating NFR-007's import isolation requirement (AC-083). Any unavailability or latency spike in CTX-002 blocks the `ConnectRepository` command in CTX-001, degrading the user-facing API independently of ingestion capacity. Synchronous validation errors from CTX-002 do surface immediately, but this benefit does not outweigh the coupling risk.

## Consequences

### Positive

- CTX-001 does not import CTX-002 packages; NFR-007 is preserved at this boundary.
- HTTP 202 Accepted is returned immediately upon event publication, satisfying FR-015 and AC-043 for repositories of any size.
- At-least-once delivery by the outbox relay (ADR-0011) provides automatic retry without application-level retry logic in CTX-001.
- Event-driven design is consistent with CON-001 and reusable for the status feedback path (ADR-0016).

### Negative

- `IngestionJob` start is eventually triggered, not instantaneous; under sustained load the relay poll interval introduces a brief delay before indexing begins.
- Synchronous validation errors originating in CTX-002 (e.g. repository unreachable at clone time) cannot be propagated back to the HTTP caller in the 202 flow; they surface only via observability (CTX-006) and the status feedback event (ADR-0016).

### Neutral

- The event transport (ADR-0011) must be operational from the first deployment.
- Reverse status feedback — `IngestionJobCompleted` / `IngestionJobFailed` back to CTX-001 — is handled separately in ADR-0016, which reuses the same event channel established here.
- The event contract (payload schema for `RepositoryConnected`, `ReindexTriggered`) must be versioned and documented as the supplier/customer boundary.

## References

- DEC-006 (resolved by this ADR)
- CTX-001, CTX-002 (integration boundary)
- NFR-007 (bounded-context isolation, AC-083)
- NFR-008 (scalable background workers)
- FR-015 (async ingestion, 202 Accepted), AC-043
- CON-001 (NATS or PostgreSQL outbox)
- ADR-0010 (deployment topology — modular monolith)
- ADR-0011 (event transport — postgres_outbox)
- ADR-0016 (ingestion-to-project status feedback — reverse direction of this integration)

## History

- 2026-06-29: Created — adopted async domain events (customer/supplier) over synchronous API call to preserve NFR-007 isolation and enable non-blocking 202 Accepted for large repository ingestion.
