// Package retrieval is the root of the CTX-003 Retrieval and Generation bounded context.
//
// Owns hybrid search, reranking, context assembly, and LLM answer generation with citations.
//
// Bounded-context isolation (ADR-0010, NFR-007): this context must not import
// another context's packages. Cross-context communication happens via published
// ports (synchronous) or domain events through the platform outbox/relay
// (asynchronous, internal/platform/events). Subsequent cards add the domain,
// application, and infrastructure layers beneath this package.
package retrieval
