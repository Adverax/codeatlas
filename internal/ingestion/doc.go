// Package ingestion is the root of the CTX-002 Ingestion bounded context.
//
// It owns the background pipeline that turns a repository into an indexed
// knowledge base: clone, detect structure, scan for secrets, chunk, embed,
// record per-file outcomes, and complete with a snapshot. The work is decomposed
// into sub-packages, each a component from the architecture model:
//
//   - job    — IngestionJob aggregate (AGG-002) + Orchestrator (COMP-007),
//     event Consumer (POL-001/POL-002) and competing-consumer Worker.
//   - queue  — Job Queue Adapter (COMP-008): durable Redis queue with idempotent
//     claim, visibility timeout, and crash recovery (ADR-0015).
//   - clone  — Repository Cloner / Git ACL (COMP-009): read-only HTTPS clone.
//   - detect — Structure Detector & Exclusion Filter (COMP-010).
//   - secret — Secret Scanner (COMP-011, ADR-0014): the pre-chunk gate enforcing
//     INV-008 / NFR-005 (no secret value reaches a chunk or an external call).
//   - events — Ingestion Event Publisher (COMP-016): builds the IngestionJob /
//     File* / SecretDetected outbox events.
//   - jobpg  — PostgreSQL adapters (store, snapshot, connection/exclusion
//     resolvers) writing state + events in one transaction (ADR-0011).
//
// Bounded-context isolation (ADR-0010, NFR-007): this context imports no other
// context's packages. Cross-context input arrives as domain events from the
// platform outbox/relay (internal/platform/events); the repository credential is
// resolved through the platform credential seam (internal/platform/credentials),
// never via a CTX-001 import and never through an event payload.
package ingestion
