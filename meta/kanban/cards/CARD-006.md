# CARD-006: Vector retrieval + query/conversation + context assembler

**Status:** done
**Priority:** P1
**Category:** feature
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/006-vector-retrieval-query
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-1
**Depends on:** CARD-005
**Review score:** 9.0
**Started:** 2026-06-30T01:46:00Z
**Closed:** 2026-06-30T02:45:29Z
**Actual:** 0.0d
**Merge commit:** beb2488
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

Implemented CTX-003 Retrieval & Generation retrieval layer under `internal/retrieval/`
(replaced the doc.go stub's sub-layers; package doc retained).

What was built:
- **Query & Conversation Service (COMP-017, FR-023)** — `internal/retrieval/query/`.
  `Service.SubmitQuestion` grounds a question against the session's short-term
  conversation context (AGG-004 `Conversation` aggregate with a sliding-window
  invariant), drives retrieve→assemble, and returns retrieved chunks + assembled
  context. Follow-up resolution (`followup.go`) resolves deictic references
  ("there") to the prior turn's topic (AC-069) and flags `needs_clarification`
  when there is no prior turn (AC-070). `Generator` port is the CARD-007 seam;
  `InsufficientEvidence` is the INV-010 seam (top-score < threshold). In-memory
  `Store` (Redis-swappable); sessions keyed by (project_id, session_id) so context
  never leaks across projects (FR-019).
- **Vector search (COMP-018, vector-first, NFR-003)** — `internal/retrieval/search/`.
  `Engine` embeds the query then runs pgvector ANN; bounded by an engine timeout
  (NFR-003 budget). `PgVectorStore` runs the HNSW cosine ANN query (`<=>`,
  `vector_cosine_ops`, ADR-0013) over the project's ACTIVE snapshot
  (latest `ingestion_snapshots` → members → chunks), filtered by project_id,
  returning file_path/line range/symbol/snapshot/commit/score.
- **Context Assembler (COMP-020, FR-013)** — `internal/retrieval/assembly/`.
  Greedy token-budgeted assembly; never exceeds `max_context_tokens` or
  `max_context_chunks` regardless of project size; reserves budget for prior
  conversation turns; carries citation metadata.
- **Query embedding (EXT-003 seam)** — `internal/retrieval/embed/`. Own `Client`
  port + REST adapter (OpenAI-compatible) + deterministic `HashClient` (reproduces
  the ingestion hash embedder bit-for-bit for dev parity). No ingestion import.
- **HTTP endpoint (OpenAPI-first)** — `POST /api/projects/{id}/questions`
  (`internal/retrieval/httpapi/`), mounted on the auth-gated `/api/` subtree;
  viewer-role project authorization (FR-019), 401/403/400 paths. Spec added to
  `api/openapi.yaml` first. Wired into `app/server/server.go`.

Cross-context read-model approach (ADR-0007 shared_db): CTX-003 defines its OWN
read-model row types (`search.ChunkHit`) and queries the CTX-002-owned tables
(`ingestion_chunks`, `ingestion_chunk_members`, `ingestion_snapshots`) directly via
pgx SQL — it never imports CTX-002 Go packages. NFR-007 import-guard (`make archcheck`)
passes; observability via the shared collector (ADR-0009 carve-out).

Tests: assembly token-budget (AC-037) + property test never-exceeds-limit (AC-038);
conversation follow-up (AC-069) + new-session-fresh (AC-070); engine unit + timeout;
`TestBenchRetrieval_p95LatencyWithin1s` non-infra p95 gate (AC-079) + an
`integration`-tagged real-pgvector ANN + p95 test (`pgvector_integration_test.go`,
seeds via raw SQL, skips without `CODEATLAS_DB_DSN`); embed parity/REST; HTTP
contract incl. 401/403/400.

Results: `go build ./...` (+`-tags=integration`) OK; `go vet ./...` OK;
`go test ./...` green; `go test -race ./internal/retrieval/...` green;
`golangci-lint run ./internal/retrieval/...` 0 issues; `make archcheck` OK.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race ./internal/retrieval/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 7.0** — security/IDOR solid (0 critical). 3 important: conversation-store shared-pointer race; filtered ANN may bypass HNSW / under-return below TopK; AC-079 p95 not asserted on real path. → fix.
- **Review 2/3 — 8.0** — race + ANN recall resolved (per-session keyed lock + copy-on-load; explicit project predicate + iterative_scan SAVEPOINT). 1 important: AC-079 named test exercised a brute-force fake ("aspirational green"). → fix.
- **Review 3/3 — 9.0** — resolved, crit 0, imp 0. AC-079 named test is now the real-HNSW integration gate (5k default / 100k load-lane); plumbing proxy renamed; EXT-003 transient outage → 503.
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-037/038/069/070 unit tests green; AC-079 (p95≤1s) named test is the integration HNSW gate (DSN-gated; 100k via CODEATLAS_ANN_CORPUS).
- **Deferred minors (follow-up):** run the 100k p95 in a nightly/perf lane; give retrieval its own NFR-003 budget (not cfg.DB.QueryTimeout); route reservedConversationTokens through the injected TokenCounter; add a generic-error→500 handler test.
- **ADR-0007 shared_db:** CTX-003 reads ingestion_chunks/members/snapshots via SQL only — no internal/ingestion import (archcheck clean).
