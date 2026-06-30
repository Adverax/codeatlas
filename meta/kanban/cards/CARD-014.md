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

**2026-06-30 — Implemented (golang-pro).** Built the standalone CTX-004 Agent
Memory bounded context under `internal/agentmemory/` (replaced the doc.go stub),
covering FR-022. FR-023 (short-term conversational context, AC-069/AC-070) was
already delivered by the Conversation aggregate in CTX-003 (`internal/retrieval/
query/conversation.go`); not duplicated here per ADR-0008 lifecycle separation.

Layers (ports & adapters, DDD):
- `memory/` — AGG-005 aggregate. INV-011 (no persist without ≥1 source citation)
  and INV-012 (require memory_type/content/source/confidence + confidence-threshold
  gate, default min = medium) enforced in the constructor. Idempotency key =
  sha256(content) + sha256(sorted citation set) (AC-067). Property tests
  `TestProperty_INV011_*` and `TestProperty_INV012_*`.
- `service/` — COMP-024 Agent Memory Service: StoreAgentMemory confirms citations
  reference real chunks (drops unconfirmed), validates the aggregate, upserts
  idempotently, emits AgentMemoryStored. AC tests AC-065/066/067/068 pass.
- `store/` — COMP-026 pgx adapter implementing service.Repository,
  service.CitationValidator (reads `ingestion_chunks` via raw SQL — ADR-0007
  shared_db read, no Go import), api.RetrievalPort, plus MarkCitationsStale for
  prune handling. Also an `InMemory` adapter for infra-free unit tests.
- `api/` — COMP-025 Memory Retrieval API: the published in-process `RetrievalPort`
  CTX-003 consumes (CTX-003 wiring intentionally out of scope).
- Migration **0008** (`0008_agent_memory.{up,down}.sql`): `agent_memory` +
  `agent_memory_citations` (no FK to ingestion_chunks so retention prunes mark
  citations stale rather than cascade-delete the entry). CARD-015 uses 0009.

Note: the card body's 5 memory_type values (architecture_decision, business_rule,
convention, glossary_term, known_risk) were used as authoritative (AC-068);
differs from the alternate set in the task brief (project_convention/user_preference).

Gates: `go build ./...` OK; `go vet ./...` OK; `go vet -tags=integration
./internal/agentmemory/...` OK; `go test ./...` OK; `go test -race
./internal/agentmemory/...` OK; `make archcheck` OK (0 cross-context violations).
Integration tests are `//go:build integration` + skip without CODEATLAS_DB_DSN.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race ./internal/agentmemory/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 6.0** — CRITICAL: external-ref-only citation bypassed chunk verification → persisted unverified memory (INV-011/AC-066). 2 important: caller MinConfidence could lower the gate (INV-012); no production wiring. → fix.
- **Review 2/3 — 9.0** — CRITICAL resolved at BOTH layers (domain constructor requires a ChunkID-bearing citation; service requires ≥1 validator-CONFIRMED chunk after dropping unconfirmed — external-only + non-existent-chunk rejected). Confidence floor clamped; context constructed live at composition root; type-on-conflict + un-stale fixed.
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-065/066/067/068 + INV-011/012 property tests green; FR-023 short-term context (TestConversation_*) from CARD-006.
- **Deferred (documented follow-ups, need CTX-003/CTX-002 seams):** agent-loop store-trigger; retrieval "Known facts" prepend in CTX-003; prune→MarkCitationsStale hook. Tracked as backlog.
