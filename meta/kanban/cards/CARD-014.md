# CARD-014: Agent Memory context

**Status:** in_progress
**Priority:** P3
**Category:** feature
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/014-agent-memory
**Worktree:** ../codeatlas-card-014
**Source:** meta/architecture/handoff.md#increment-3
**Depends on:** CARD-007
**Review score:** —
**Started:** 2026-06-30T12:08:00Z
**Closed:** —
**Actual:** —
**Merge commit:** —
**Blocked by:** —

## What to implement

Implement the Agent Memory bounded context (CTX-004) as a standalone context consumed by CTX-003 (Retrieval & Generation) before context assembly. This implements ADR-0008 (standalone memory context) and ADR-0007 (shared-db read coupling accepted for CTX-003 → CTX-004 reads).

The Agent Memory Service (`internal/agentmemory/service/**.go`, COMP-024) handles `StoreAgentMemory` commands. A memory entry may only be persisted if it has at least one `source_citations` (chunk_id references) — entries without a citation from an indexed chunk are rejected (INV-011, AC-066). Valid `memory_type` values are: `architecture_decision`, `business_rule`, `convention`, `glossary_term`, `known_risk`. Invalid types return 422 (INV-012, AC-068). Storing the same content+source combination is idempotent — refresh `updated_at` instead of creating a duplicate (AC-067).

The Memory Store / Citation Validator (`internal/agentmemory/store/**.go`, COMP-026) persists memory entries to PostgreSQL. The citation validator cross-checks that the referenced chunk_ids exist in the chunks table before allowing storage. When a chunk is pruned (snapshot retention), associated memory entries' citations are marked stale but the memory entry itself is retained.

The Memory Retrieval API (`internal/agentmemory/api/**.go`, COMP-025) exposes a retrieval interface consumed by COMP-017 (Query & Conversation Service). Before context assembly, COMP-017 queries COMP-025 for relevant memories (by project_id + semantic similarity or keyword match on memory content). Retrieved memories are prepended to the context window as a "Known facts" section, giving the LLM stable background knowledge without re-deriving it from chunks each time.

## Acceptance criteria

### FR-022

**AC-065**
- Given: an answer that identifies a confirmed architectural decision (PostgreSQL chosen over MongoDB) backed by a chunk from an ADR file with confidence=high
- When: StoreAgentMemory is called
- Then: AgentMemoryStored emitted; entry carries memory_type=architecture_decision, source_citations=[chunk_id], confidence=high
- Test: `TestAgentMemory_StoresConfirmedDecision`

**AC-066**
- Given: an inference made by the LLM with no supporting chunk (e.g. "the team probably uses microservices based on naming conventions")
- When: the system evaluates whether to store it
- Then: StoreAgentMemory not called; AgentMemoryStored not emitted; the inference is used in the answer only but not persisted
- Test: `TestAgentMemory_DoesNotStoreUnconfirmedInference`

**AC-067**
- Given: an AgentMemory entry with memory_type=business_rule and content="payments use idempotency keys" already stored for project P
- When: StoreAgentMemory is called again with identical content+source
- Then: no duplicate entry created; existing entry's updated_at refreshed
- Test: `TestAgentMemory_IdempotentForSameContentAndSource`

**AC-068**
- Given: StoreAgentMemory called with memory_type="invalid_type"
- When: the command is processed
- Then: returns 422; AgentMemoryStored not emitted
- Test: `TestAgentMemory_RejectsInvalidMemoryType`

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

## Architecture context

- **FR:** FR-022, FR-023
- **NFR:** —
- **ADR:** ADR-0008, ADR-0007
- **Components:** COMP-024 — Agent Memory Service, COMP-025 — Memory Retrieval API, COMP-026 — Memory Store / Citation Validator
- **Trace:** meta/architecture/trace.yml

## Worktree notes

—
