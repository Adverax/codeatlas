// Package projectmanagement is the root of the CTX-001 Project Management bounded context.
//
// Owns the workspace lifecycle: creating projects, connecting Git repositories, configuring exclusion rules and LLM data policies, and triggering reindexing.
//
// Bounded-context isolation (ADR-0010, NFR-007): this context must not import
// another context's packages. Cross-context communication happens via published
// ports (synchronous) or domain events through the platform outbox/relay
// (asynchronous, internal/platform/events). Subsequent cards add the domain,
// application, and infrastructure layers beneath this package.
package projectmanagement
