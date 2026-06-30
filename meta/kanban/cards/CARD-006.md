# CARD-006: Vector retrieval + query/conversation + context assembler

**Status:** in_progress
**Priority:** P1
**Category:** feature
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/006-vector-retrieval-query
**Worktree:** ../codeatlas-card-006
**Source:** meta/architecture/handoff.md#increment-1
**Depends on:** CARD-005
**Review score:** —
**Started:** 2026-06-30T01:46:00Z
**Closed:** —
**Actual:** —
**Merge commit:** —
**Blocked by:** —

## What to implement

Implement the Retrieval & Generation bounded context (CTX-003) retrieval layer. The Query & Conversation Service (`internal/retrieval/query/**.go`, COMP-017) is the entry point for `SubmitQuestion`. It accepts a natural-language question, maintains short-term conversational context within a session (a sliding window of prior turns stored in memory or Redis), and orchestrates the retrieve → assemble pipeline.

The Hybrid Search Engine (`internal/retrieval/search/**.go`, COMP-018) in this increment handles vector-only search (the FTS side is added in CARD-008). Embed the question using EXT-003, then execute an ANN search against pgvector using an HNSW index on the chunks table, filtered by `project_id` and the user's permission scope. The search must complete within 1 s p95 over 100k chunks (NFR-003 baseline). Shared-db reads across contexts are explicitly accepted (ADR-0007).

The Context Assembler (`internal/retrieval/assembly/**.go`, COMP-020) takes the ranked chunk list and builds the LLM prompt context. It must enforce a token budget: sum chunk tokens greedily from the top-ranked chunks until the configured `max_context_tokens` limit is reached. Each chunk entry in the assembled context must carry `file_path`, `line_range`, `symbol_name`, and `snapshot_id` for citation. Never pass the entire project to the LLM (FR-013 hard constraint).

For the short-term context (FR-023): maintain a per-session list of prior (question, answer) pairs. On each new question, prepend the last N turns to the context window before assembling. Start fresh for new sessions (no prior context assumed).

## Acceptance criteria

### FR-013

**AC-037**
- Given: 100 reranked chunks for a question about the auth module
- When: context assembly runs with a 4 000-token budget
- Then: context passed to LLM contains ≤top-K chunks (K determined by token budget); each chunk entry carries file_path, line_range, symbol_name, snapshot_id
- Test: `TestContextAssembly_RespectsTokenBudget`

**AC-038**
- Given: a project with 50 000 chunks total
- When: context assembly runs for any question
- Then: LLM prompt never exceeds the configured token limit regardless of project size; total chunk count in context ≤ max_context_chunks setting
- Test: `TestContextAssembly_NeverExceedsTokenLimit`

### FR-023

**AC-069**
- Given: a conversation where turn 1 asked about "the payments module" and received an AnswerGenerated for it
- When: the user asks "What are the risks there?" as turn 2
- Then: system resolves "there" to "the payments module" from conversation context; retrieval scoped to payments-related chunks
- Test: `TestConversation_FollowUpUsesConversationContext`

**AC-070**
- Given: a brand-new conversation session (no prior turns)
- When: the user asks "What are the risks there?"
- Then: system does not assume any prior module context; asks for clarification or returns a broad response without scope assumption
- Test: `TestConversation_NewSessionStartsFresh`

### NFR-003 (baseline)

**AC-079**
- Given: a project with 100 000 indexed chunks
- When: hybrid search (vector + keyword) runs for a representative query
- Then: p95 retrieval latency ≤ 1 000 ms
- Test: `BenchRetrieval_p95LatencyWithin1s`

## Architecture context

- **FR:** FR-013, FR-023
- **NFR:** NFR-003
- **ADR:** ADR-0007
- **Components:** COMP-017 — Query & Conversation Service, COMP-018 — Hybrid Search Engine (vector-first), COMP-020 — Context Assembler
- **Trace:** meta/architecture/trace.yml

## Worktree notes

—
