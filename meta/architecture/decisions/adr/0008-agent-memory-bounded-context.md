# ADR-0008: Agent Memory bounded context

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

codeatlas maintains two distinct kinds of knowledge relevant to a Q&A session:
short-term conversational context (the current session's question/answer turns, owned
by the Conversation aggregate AGG-004 in CTX-003) and stable, cross-session project
knowledge such as confirmed architecture decisions, business rules, and conventions
(owned by the AgentMemory aggregate AGG-005 per FR-022). These two aggregates have
fundamentally different lifecycles: Conversation entries are transient and session-scoped
(discarded when the session ends), whereas AgentMemory entries are persistent and
project-scoped (retained indefinitely until explicitly invalidated). The bounded-context
model (NFR-007) requires that cohesive lifecycle, invariant, and persistence boundaries
align — placing aggregates with different persistence and ownership models in the same
context creates a "boundary smell." CTX-004 (Agent Memory) is currently specified as a
standalone context in the context map (DEC-008), but an alternative is to merge AGG-005
into CTX-003 (Retrieval and Generation) as an internal sub-domain, eliminating a
cross-context call on the critical Q&A path. The codeatlas deployment model is a
modular monolith (per the decision tracked in DEC-010), which means this boundary
carries no network hop — it is an in-process Go package boundary enforced by import
guards (AC-083).

## Decision

We will keep Agent Memory (CTX-004, AGG-005) as a standalone bounded context with
its own persistence boundary; CTX-003 queries it via an internal synchronous call
during context assembly before invoking the LLM. This satisfies NFR-007's lifecycle
isolation principle: AgentMemory is persistent and project-scoped, while Conversation
is session-scoped and transient; placing both inside CTX-003 would conflate two
distinct domain lifecycles. Because the overall deployment is a modular monolith
(ADR-0010), the boundary costs one in-process function call — there is no network
hop, no serialisation overhead, and no additional service to operate.

## Alternatives considered

### merged_into_ctx003

Collapse AGG-005 into CTX-003 as an internal sub-domain, making memory lookup an
in-process step within the same context, with no cross-context interface at all. This
was rejected because: (1) it mixes two domain lifecycles inside a single context —
session-scoped Conversations and persistent AgentMemory — creating a conceptual
cohesion problem that will compound as the memory model evolves; (2) it makes a future
extraction of AgentMemory into a standalone service (post-MVP, if memory features grow)
a breaking refactor rather than a clean lift; and (3) the modular monolith chosen in
ADR-0010 makes the standalone-context overhead negligible (one in-process call).

## Consequences

### Positive

- Clean lifecycle separation is expressed structurally: CTX-003 owns session-scoped
  data; CTX-004 owns persistent project-scoped data. This aligns with NFR-007 and
  avoids an "Anemic Context" where two unrelated lifecycles coexist.
- CTX-004 can evolve its memory storage model (e.g., add memory ranking, decay,
  or external knowledge-graph backing) independently of CTX-003's retrieval and
  generation logic.
- The internal sync_api call from CTX-003 to CTX-004 is well-defined (FR-022,
  FR-023) and integration-testable as a published contract, not an implementation detail.
- Post-MVP, if Agent Memory needs independent scaling or a dedicated persistence
  backend, it can be extracted into a separate service without touching CTX-003.

### Negative

- One additional context boundary must be integration-tested for a capability whose
  current footprint is small: one aggregate (AGG-005), one command (StoreAgentMemory),
  one event (AgentMemoryStored).
- Every Q&A call (SubmitQuestion → context assembly) must cross the CTX-003→CTX-004
  boundary to fetch relevant AgentMemory entries, even when the memory store is empty.
  In the modular monolith this is negligible, but it is a real coupling point.

### Neutral

- The CTX-003→CTX-004 integration is classified as customer_supplier (sync_api) in the
  context map; CTX-004 sets the memory-retrieval contract and CTX-003 consumes it.
- The import guard rule (AC-083, NFR-007) must be enforced between CTX-003 and CTX-004
  packages, as with all other context pairs.
- The shared PostgreSQL database (per ADR-0010) means CTX-004's AgentMemory table lives
  in the same schema as CTX-003's Conversation tables, but CTX-004 owns its schema
  partition exclusively.

## References

- DEC-008 (resolved by this ADR)
- CTX-003 (Retrieval and Generation — consumer of CTX-004's memory retrieval contract)
- CTX-004 (Agent Memory — this decision's subject)
- AGG-004 (Conversation — session-scoped aggregate in CTX-003)
- AGG-005 (AgentMemory — persistent aggregate in CTX-004)
- NFR-007 (bounded-context isolation — 0 cross-context import violations)
- FR-022 (stable cross-session project knowledge requirement)
- FR-023 (short-term conversational context requirement)
- ADR-0007 (how CTX-003 accesses Chunk data from CTX-002 — related boundary decision)
- ADR-0010 (modular monolith deployment topology — makes this boundary cost-free at runtime)

## History

- 2026-06-29: Created — Agent Memory retained as standalone CTX-004 to enforce
  lifecycle separation; modular monolith topology (ADR-0010) makes the boundary
  operationally free.
