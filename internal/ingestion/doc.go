// Package ingestion is the root of the CTX-002 Ingestion bounded context.
//
// Owns the background pipeline that turns a repository into an indexed knowledge base: clone, parse, chunk, embed, store, and prune.
//
// Bounded-context isolation (ADR-0010, NFR-007): this context must not import
// another context's packages. Cross-context communication happens via published
// ports (synchronous) or domain events through the platform outbox/relay
// (asynchronous, internal/platform/events). Subsequent cards add the domain,
// application, and infrastructure layers beneath this package.
package ingestion
