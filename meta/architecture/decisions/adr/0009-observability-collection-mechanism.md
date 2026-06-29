# ADR-0009: Observability collection mechanism

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

codeatlas must emit structured logs and metrics for every significant pipeline event:
ingestion runs, per-file outcomes, retrieval queries, reranking, context assembly, LLM
calls, token usage, latency, and cost per question (FR-024, NFR-009). This observability
capability is assigned to CTX-006 (Platform Observability), a cross-cutting context
with no domain aggregate (aggregates: [] by design in contexts.yml). Three contexts
produce primary telemetry: CTX-001 (project lifecycle events), CTX-002 (ingestion
pipeline metrics), and CTX-003 (retrieval and generation telemetry). Three integration
patterns are available: (a) a shared Go library imported at emit points in each context,
(b) a CTX-006 subscriber on the existing domain-event bus (per CON-001 — NATS or
PostgreSQL outbox), or (c) a separate sidecar process receiving metric pushes over a
local transport. The MVP deployment constraint is Docker Compose (CON-004), which
mandates minimal operational overhead and a lean container count. NFR-007 requires zero
cross-context import violations, but any implementation of CTX-006 as a library
inherently requires every emitting context to import it. NFR-009 requires 100% pipeline
event observability, meaning all pipeline stages — including internal latency timings
and token counts that do not surface as domain events — must be captured.

## Decision

We will implement CTX-006 as a shared Go library (structured logger + metrics client)
that all emitting contexts import and call at emit points; metrics are exported to
Prometheus-compatible endpoints or stdout with no additional service process. This is
an explicit, documented carve-out from NFR-007's import-guard rule: the observability
library is categorised alongside other permitted shared packages (e.g., domain event
types, error codes) and excluded from the cross-context import prohibition. This
satisfies CON-004 (zero extra containers), achieves NFR-009 (all pipeline stages
reachable in-process, including internal timing spans not surfaced as domain events),
and adds no latency or reliability risk to metric emission since all calls are
in-process with no remote dependency.

## Alternatives considered

### event_bus_subscriber

CTX-006 subscribes to all domain-event subjects on the NATS/outbox bus already
mandated by CON-001, deriving metrics from the event stream without any library import
in application contexts. This was rejected because: (1) not all observable data surfaces
as domain events — internal latency spans (retrieval_latency_ms, llm_latency_ms),
raw token counts, and cost_usd are generated inside pipeline steps and would require
supplemental structured logging regardless, re-introducing a library import; (2) the
event bus must be fully operational for observability to function, creating an
availability coupling on the observability path itself; and (3) CTX-006 would need to
reconstruct timing and cost data by correlating event timestamps, which is fragile and
does not reach the 100% coverage required by NFR-009.

### separate_sidecar_service

CTX-006 runs as a separate process receiving structured log lines or metric payloads
over a local Unix socket or HTTP endpoint, eliminating library imports in application
contexts and achieving strict NFR-007 compliance. This was rejected because: (1) it is
over-engineered for a Docker Compose MVP (CON-004) — adding a sidecar container and
a local RPC hop for every metric emission; (2) the local RPC hop on every emit point
introduces a failure mode (sidecar unavailable) on the hot path of all pipeline stages;
and (3) the engineering cost of building a custom push receiver is not justified when
the shared-library approach delivers the same observability coverage with zero
operational overhead.

## Consequences

### Positive

- Zero operational overhead: no additional Docker Compose service, no broker
  dependency, no network calls on the metric emission path.
- All pipeline stages — including internal timing spans and LLM token counts that
  never surface as domain events — are trivially instrumented via direct in-process
  calls, directly satisfying NFR-009 (100% observable pipeline events).
- Prometheus-compatible export is a standard Go pattern; no custom protocol or
  receiver service is required.
- In-process calls mean observability is always available; there is no external
  dependency that can make metrics unavailable while the application is running.

### Negative

- The shared-library import is an explicit carve-out from NFR-007's import-guard
  rules. This exception must be documented in the import-guard configuration (AC-083)
  to prevent the rule from flagging CTX-006 imports as violations. Future maintainers
  must understand that CTX-006 is permitted cross-context, unlike other contexts.
- Once all contexts depend on the shared library, evolving CTX-006 independently
  (e.g., changing the structured-log schema, switching metrics backends) requires a
  coordinated update across all importing contexts — there is no independent deployment
  boundary for CTX-006.
- If CTX-006 needs to be replaced by a dedicated observability service post-MVP,
  all emit-point call sites must be refactored to push rather than calling in-process.

### Neutral

- The import-guard tool configuration (NFR-007, AC-083) must list CTX-006 as a
  permitted shared dependency alongside domain interface packages.
- Prometheus scrape endpoints and/or stdout log aggregation (e.g., via a sidecar log
  shipper in production) must be configured as part of the Docker Compose setup and
  any future Kubernetes deployment.
- Post-MVP, if CTX-006 grows beyond a thin library (e.g., adds alerting rules,
  anomaly detection), the shared-library pattern can be replaced without changing the
  decision recorded here — a future ADR would supersede this one.

## References

- DEC-009 (resolved by this ADR)
- CTX-001, CTX-002, CTX-003 (primary telemetry producers that import CTX-006)
- CTX-006 (Platform Observability — this decision's subject)
- NFR-009 (100% observable pipeline events requirement)
- NFR-007 (bounded-context isolation — shared-library is an explicit exception)
- CON-004 (Docker Compose MVP deployment — zero extra containers)
- FR-024 (structured metrics and logs for all pipeline stages)
- ADR-0010 (modular monolith deployment topology — context for why the library
  pattern is operationally viable)
- ADR-0011 (event transport choice — clarifies why event_bus_subscriber is
  insufficient for full observability coverage)

## History

- 2026-06-29: Created — shared Go library chosen for CTX-006 with an explicit
  NFR-007 carve-out; sidecar and event-bus alternatives rejected as over-engineered
  or incomplete for 100% pipeline coverage.
