// Package generation is the CTX-003 Answer Generator / LLM anti-corruption layer
// (COMP-021, EXT-002, FR-006/FR-007/FR-008). It is the single seam through which
// CodeAtlas talks to an external LLM, and the single enforcement point for the
// project's LLM data policy (ADR-0017).
//
// Given the token-budgeted assembled context (COMP-020), the question, and the
// short-term conversation context, the generator:
//
//   - enforces the LLM data policy (FR-020, ADR-0017): deny_external_llm
//     short-circuits before any EXT-002 call; mask_sensitive_data redacts the
//     assembled prompt through the shared platform masker before sending it;
//   - on insufficient evidence (INV-010, FR-008) returns an explicit
//     "I cannot confirm from the indexed sources" answer WITHOUT calling the LLM,
//     so a sparse index can never be answered with fabrication;
//   - otherwise calls the LLM behind a resilient adapter (per-attempt timeout,
//     bounded retries with backoff) and parses a structured Facts / Reasoning /
//     Assumptions answer (FR-007);
//   - enforces citations (INV-009, FR-006): every Fact is grounded in a retrieved
//     chunk, and an answer with no resolvable grounding is downgraded to the
//     insufficient-evidence response rather than emitted as a confident answer.
//
// Bounded-context isolation (NFR-007): this package imports only its own retrieval
// context, the platform shared kernel (config-free masker, the LLM-policy port is
// satisfied by an adapter wired in app/server over CTX-001), and — for the
// answer/citation seam types — the sibling query package. It never imports the
// ingestion or projectmanagement contexts.
package generation
