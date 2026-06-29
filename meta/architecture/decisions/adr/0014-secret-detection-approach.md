# ADR-0014: Secret Detection Approach

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

NFR-005 mandates zero secret leaks at all times during and after ingestion (0 incidents). INV-008 and FR-018 require that secrets — API keys, private keys, passwords, tokens, `.env` files, and certificates — are detected and excluded before any chunking or embedding call. Specifically, a detected secret must prevent the file from being chunked (no chunk is created), prevent any call to EXT-003 (embedding model) or EXT-002 (LLM), emit a `SecretDetected` event with the file path but not the secret value, and emit `FileSkipped` with `skip_reason=secret_detected` (POL-003, AC-051, AC-053, AC-054).

This is a pre-chunking gate inside the `ProcessFile` pipeline stage. The question is whether to implement the scanner in-house (curated regexes plus Shannon entropy threshold) or to wrap an established, actively maintained scanning library (gitleaks-style ruleset plus entropy). The security criticality of NFR-005 — a single missed secret is a critical incident — makes false negatives far more dangerous than false positives.

## Decision

We adopt the **established_library** approach: the `ProcessFile` pre-chunking stage wraps a maintained gitleaks-style scanner that applies a broad ruleset of known secret patterns combined with Shannon entropy analysis. A positive detection emits `SecretDetected` and `FileSkipped`, excluding the entire file before any EXT-003 or EXT-002 call (INV-008, POL-003). The scanner runs as the first gate in the `ProcessFile` stage so that no secret content reaches any downstream component.

A mature, community-maintained ruleset provides broader pattern coverage — minimising false negatives — and reduces the in-house maintenance burden on a security-critical component where missing a new secret type constitutes a critical NFR-005 failure.

## Alternatives considered

### inhouse_regex_entropy
Build a purpose-built detector: curated regex patterns for known key formats (AWS AKIA, GitHub tokens, PEM headers, etc.), a Shannon entropy threshold, and hardcoded extension rules for `.env` and certificate files. This gives full control over patterns and helps target the false-positive goal (AC-052). However, it means reinventing a problem already well-solved by maintained tools; any uncovered secret format is an immediate NFR-005 / INV-008 failure. The ongoing maintenance burden — keeping pattern coverage current as new service credential formats emerge — is a systemic risk for a security-critical path that the team should not own from scratch.

## Consequences

### Positive
- Broad, actively maintained ruleset minimises false negatives; directly serves the zero-leak NFR-005 guarantee (AC-051, AC-053, AC-054, AC-081).
- Reduces the volume of security-critical detection logic the team must write and test in-house.
- Shannon entropy analysis catches high-entropy strings not covered by named patterns, providing defence-in-depth.
- The scanner's ruleset is reusable as the detection engine for ADR-0017 (LLM masking layer), providing a single source of truth for "what is sensitive" across ingestion and generation.

### Negative
- Introduces an external dependency with a licensing model and ruleset update cadence to track; the team must evaluate and pin scanner versions.
- Generic rulesets produce false positives (e.g. high-entropy test fixture data flagged as secrets); tuning AC-052 (no false positive on clean files) against the library's defaults requires effort and ongoing maintenance of a suppression/allowlist.

### Neutral
- The scanner is invoked once per file at the `ProcessFile` stage boundary; its latency contribution to overall ingestion time must be monitored (NFR-001 ≤15 min).
- The `SecretDetected` event must carry `secret_type` and `file_path` but never the matched secret value; the scanner integration must extract the type label without surfacing the value.
- Suppression rules (allowlist) for known false positives must be configurable per project to support heterogeneous repositories.

## References

- DEC-014 (resolved by this ADR)
- NFR-005 (zero secret leaks — the critical constraint driving this decision)
- INV-008 (secrets must never reach chunk table, EXT-003, or EXT-002)
- FR-018 (secret detection and exclusion requirement)
- POL-003 (FileSkipped policy on secret detection)
- AC-051, AC-052, AC-053, AC-054, AC-081 (secret detection acceptance criteria)
- EXT-003, EXT-002 (external dependencies excluded from receiving secret content)
- ADR-0017 (LLM masking layer — reuses this detection ruleset for query-time masking)

## History

- 2026-06-29: Created — resolves DEC-014; adopts an established gitleaks-style library as the pre-chunking secret-detection gate, prioritising false-negative minimisation for NFR-005.
