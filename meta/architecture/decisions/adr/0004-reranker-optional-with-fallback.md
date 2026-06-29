# ADR-0004: Reranker Optional with Fallback

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

The retrieval pipeline for codeatlas must return ranked results within the end-to-end answer latency budget (NFR-002, ≤10 s). FR-012 (US-012) describes reranking as a first-class capability that re-scores retrieved candidates by question relevance, freshness, file type, chunk proximity, symbol metadata, documentation quality, and reference frequency. NFR-004 mandates that this reranking phase completes at p95 ≤ 2 s over up to 50 candidate chunks.

CON-002 explicitly qualifies the reranker as an *optional* model in the AI stack, alongside the required LLM provider (EXT-002) and embedding model (EXT-003). The reranker is treated as a separate external dependency (EXT-004). However, the MVP scope vision lists reranking as a core capability, and AC-035 already specifies a test for graceful degradation when EXT-004 is unreachable.

The tension is whether a deployment without EXT-004 configured is valid (fallback to raw hybrid scores from FR-011) or whether EXT-004 must always be present (mandatory). The resolution determines how many external AI providers are required for a first deployment and whether NFR-004 is a conditional or unconditional guarantee.

## Decision

We adopt the **optional_with_fallback** model: EXT-004 is an optional external dependency. When a reranker is configured, it is invoked after hybrid retrieval and NFR-004 (≤2 s p95) applies to that phase. When no reranker is configured, the retrieval pipeline returns raw hybrid scores from FR-011 and reranking is skipped entirely. AC-035 tests that the pipeline degrades gracefully — producing an AnswerGenerated response without a 5xx error — when EXT-004 is unavailable at runtime.

This aligns with the explicit "optional" qualifier in CON-002 and reduces the number of required AI provider integrations for a minimal first deployment, while preserving full reranking quality for operators who configure EXT-004.

## Alternatives considered

### mandatory_reranker
Treat EXT-004 as a required dependency; reject deployments where it is not configured. This would simplify the pipeline (no conditional branch) and guarantee the retrieval quality improvement claimed in the MVP scope vision. However, it contradicts the "optional" wording in CON-002, adds a mandatory third AI provider with its own operational overhead and availability coupling, and makes the latency budget of cross-encoder models harder to meet for large candidate sets. AC-035 already anticipates the fallback path, making a mandatory approach inconsistent with the acceptance-criteria design.

## Consequences

### Positive
- First deployment requires only two AI providers (EXT-002 + EXT-003); EXT-004 can be added incrementally.
- Matches CON-002 constraints and avoids contradicting the published AI stack definition.
- AC-035 graceful-degradation test is coherent with the chosen model; the pipeline remains available when EXT-004 fails at runtime.
- US-012 and FR-012 are fully satisfied for operators who configure the reranker.

### Negative
- Without reranking, retrieval quality may fall below the quality bar implied by the MVP scope vision; users on a no-reranker deployment will see raw hybrid scores only.
- NFR-004 becomes a conditional guarantee: the ≤2 s p95 bound applies only when EXT-004 is configured, which may cause confusion in SLA discussions.
- The pipeline contains a conditional branch (reranker present / absent) that must be maintained and tested in both states.

### Neutral
- AC-035 must be run in both configured and unconfigured-reranker states.
- Operator documentation must clearly state the quality difference between deployments with and without EXT-004.
- NFR-004 monitoring and alerting are relevant only when EXT-004 is active.

## References

- DEC-004 (resolved by this ADR)
- NFR-004 (reranking latency budget — conditional on EXT-004 presence)
- NFR-002 (overall answer latency; context for budget allocation)
- CON-002 (AI stack — optional reranker qualifier)
- FR-011, FR-012 (hybrid retrieval and reranking requirements)
- US-012 (user story for relevance reranking)
- EXT-004 (reranker external dependency)
- AC-035 (graceful degradation acceptance criterion)
- ADR-0013 (hybrid search backend that produces the raw scores used as fallback)

## History

- 2026-06-29: Created — resolves DEC-004; establishes EXT-004 as optional with raw-hybrid-score fallback, consistent with CON-002 and AC-035.
