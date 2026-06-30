// Package agentmemory is the root of the CTX-004 Agent Memory bounded context.
//
// It owns stable, source-confirmed project knowledge (AGG-005 AgentMemory)
// persisted across conversations (FR-022, ADR-0008). The context is split into
// the standard ports-and-adapters layers beneath this package:
//
//   - memory/  — the AgentMemory aggregate (AGG-005): the domain model and its
//     invariants. INV-011 (never persist without a source citation) and INV-012
//     (require memory_type/content/source/confidence and gate on a confidence
//     threshold) are enforced in the constructor and covered by property tests.
//   - service/ — the Agent Memory Service (COMP-024): handles the StoreAgentMemory
//     command, confirms citations reference real chunks, and persists idempotently.
//   - store/   — the Memory Store / Citation Validator (COMP-026): the pgx adapter
//     (migration 0008) plus an in-memory adapter for infrastructure-free tests.
//   - api/     — the Memory Retrieval API (COMP-025): the published in-process port
//     CTX-003 consumes before context assembly to fetch a project's known facts.
//
// Bounded-context isolation (ADR-0010, NFR-007): this context imports only
// internal/platform (shared kernel) and internal/observability — never another
// context's packages. It reads the shared chunk schema (ingestion_chunks) for
// citation validation via raw SQL only, the shared_db read coupling accepted by
// ADR-0007. CTX-003 consumes the api.RetrievalPort, never the store internals.
package agentmemory
