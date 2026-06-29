// Package observability is the root of the CTX-006 Platform Observability bounded context.
//
// Cross-cutting context that collects metrics and logs for all pipeline stages.
//
// Bounded-context isolation (ADR-0010, NFR-007): this context must not import
// another context's packages. Cross-context communication happens via published
// ports (synchronous) or domain events through the platform outbox/relay
// (asynchronous, internal/platform/events). Subsequent cards add the domain,
// application, and infrastructure layers beneath this package.
package observability
