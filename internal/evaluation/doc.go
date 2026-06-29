// Package evaluation is the root of the CTX-005 Quality Evaluation bounded context.
//
// Owns evaluation datasets and runs that measure RAG pipeline quality.
//
// Bounded-context isolation (ADR-0010, NFR-007): this context must not import
// another context's packages. Cross-context communication happens via published
// ports (synchronous) or domain events through the platform outbox/relay
// (asynchronous, internal/platform/events). Subsequent cards add the domain,
// application, and infrastructure layers beneath this package.
package evaluation
