// Package observability is the root of the CTX-006 Platform Observability bounded context.
//
// Cross-cutting context that collects metrics and logs for all pipeline stages.
//
// Bounded-context isolation (ADR-0010, NFR-007): this context must not import
// another context's packages. Cross-context communication happens via published
// ports (synchronous) or domain events through the platform outbox/relay
// (asynchronous, internal/platform/events).
//
// Unlike the domain contexts, CTX-006 is a shared library: per ADR-0009 it is an
// explicit, documented carve-out from the NFR-007 import-guard rule — every
// emitting context is permitted to import internal/observability at its
// event-emit points. The conformance monitor (subpackage conformance) encodes
// this exception alongside internal/platform.
//
// Subpackages:
//   - collector: the Observability Collector (COMP-030) — structured logger +
//     metrics emitter imported at every pipeline event-emit point.
//   - metrics: the Metrics & Logs Store / Exposer (COMP-031) — a dependency-free
//     Prometheus text-exposition registry served at /metrics.
//   - conformance: the Architecture Conformance Monitor (COMP-032) — the
//     import-guard static check enforcing NFR-007.
package observability
