# ADR-0017: LLM Query-Time Sensitive-Data Masking

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

CON-005 and FR-020 require that the system support a `mask_sensitive` LLM data policy
which redacts sensitive data from the assembled context before any call to the external
LLM provider (EXT-002). This requirement is distinct from the ingestion-time secret
exclusion described in ADR-0014 (DEC-014): ingestion excludes whole files that contain
secrets before chunking; query-time masking must operate over the assembled prompt
(retrieved chunks + user question) immediately before the EXT-002 call within the
CTX-003→EXT-002 anti-corruption layer.

AC-058 requires that when the `deny_external_llm` policy is active, the EXT-002 call is
short-circuited entirely. FR-020 lists `mask_sensitive` as a first-class policy option
alongside `allow` and `deny`; implementing only `deny` would leave the policy incomplete.

NFR-005 mandates zero sensitive-data leakage to external systems, making the masking step
a hard security requirement. NFR-002 constrains the end-to-end question-answering latency
(p95 ≤ a defined budget); any masking step added on the hot path contributes to this
budget and must be accounted for.

ADR-0014 established a secret-detection ruleset (an established scanner library) as the
single mechanism for identifying secrets during ingestion. The question is whether to
reuse that ruleset for query-time masking or to introduce a separate detection mechanism.

## Decision

We will reuse the ADR-0014 secret-detection ruleset as the masking mechanism inside the
CTX-003→EXT-002 anti-corruption layer. Before every EXT-002 call, the ACL runs the
established-library detector over the fully assembled prompt and redacts any matches in
place. When the `deny_external_llm` policy is active, the call is short-circuited before
detection runs (AC-058). This satisfies FR-020 (`mask_sensitive` as a first-class policy),
CON-005 (no sensitive data sent to EXT-002), and NFR-005 (zero leakage), while keeping a
single source of truth for what constitutes sensitive data across both ingestion and
generation paths.

## Alternatives considered

### Dedicated PII/sensitive-data masker

Build or integrate a purpose-built PII and sensitive-data masker tuned for natural-language
prompt text (e.g., a named-entity recognizer that identifies credential-like patterns in
free-form prose). This would give better precision for natural-language context where
file-exclusion heuristics may not transfer cleanly. Rejected for MVP because it is
additional scope, introduces a second definition of "sensitive" that diverges from
ADR-0014 and must be kept in sync, and no current user story justifies the precision
improvement over the established ruleset for code-repository content.

### Deny-only (defer masking to post-MVP)

Implement only the `deny_external_llm` short-circuit (AC-058) and defer true
`mask_sensitive` redaction to a post-MVP phase, satisfying the hard CON-005 requirement
with the cheapest implementation. Rejected because FR-020 lists `mask_sensitive` as a
first-class policy option — shipping only `deny` leaves the policy model incomplete and
forces a post-MVP interface change. It also creates two divergent detection paths if
masking is added later without reusing ADR-0014.

## Consequences

### Positive

- A single detection codebase (ADR-0014 established-library ruleset) serves both
  ingestion exclusion and query-time masking; what is detected as a secret at ingest
  time is also redacted at query time, maintaining consistent NFR-005 compliance.
- Lower build cost compared to a dedicated masker: no new detection logic, no second
  ruleset to maintain, and the library's detection quality is already validated by the
  ADR-0014 decision.
- FR-020 `mask_sensitive` is fully implemented as a first-class policy option, not
  deferred, keeping the LLM data-policy model complete at MVP launch.

### Negative

- The file-based exclusion rules in the ADR-0014 ruleset (e.g., skip `.env` files,
  detect key-format patterns in file content) may over-mask or under-mask free-form
  prompt text, where the same byte sequence appears in a different syntactic context
  (e.g., an example token in a comment versus a live credential).
- The masking step runs on the hot path of every question-answering request where the
  policy is `mask_sensitive`, adding per-question latency that must be budgeted within
  NFR-002; the ruleset's scan cost over the assembled prompt must be benchmarked.

### Neutral

- The CTX-003→EXT-002 anti-corruption layer is the single enforcement point; all
  future LLM provider integrations must pass through it and inherit the masking step.
- The `deny_external_llm` short-circuit (AC-058) bypasses detection entirely and
  requires no masking cost; the latency concern applies only to the `mask_sensitive`
  policy path.
- Ruleset updates in ADR-0014 (e.g., new secret patterns) automatically propagate to
  query-time masking, which is desirable for security but requires regression-testing
  the masking behavior whenever the ruleset changes.

## References

- DEC-017 (resolved by this ADR)
- CON-005 (no sensitive data sent to external LLM providers)
- FR-020 (LLM data policy: allow / mask\_sensitive / deny\_external\_llm)
- AC-058 (deny\_external\_llm short-circuits EXT-002 call)
- NFR-005 (zero sensitive-data leakage)
- NFR-002 (end-to-end question-answering latency budget)
- ADR-0014 (secret-detection ruleset reused for query-time masking)

## History

- 2026-06-29: Created — adopted `reuse_secret_ruleset` for query-time LLM masking:
  the ADR-0014 established-library detector runs over the assembled prompt inside the
  CTX-003→EXT-002 ACL before every EXT-002 call, satisfying FR-020 and CON-005 with
  a single detection codebase.
