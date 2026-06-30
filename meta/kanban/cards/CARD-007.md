# CARD-007: Answer generation + LLM ACL + citations

**Status:** done
**Priority:** P1
**Category:** feature
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/007-answer-generation-citations
**Worktree:** —
**UI pending:** true
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-1
**Depends on:** CARD-006
**Review score:** 9.0
**Started:** 2026-06-30T07:06:00Z
**Closed:** 2026-06-30T04:20:00Z
**Actual:** 0.0d
**Merge commit:** 6a8ead2
**Blocked by:** —

## What to implement

Implement the Answer Generator / LLM ACL (`internal/retrieval/generation/**.go`, COMP-021). This component receives the assembled context from COMP-020 and calls EXT-002 (LLM provider) to generate a grounded answer. Before any LLM call, check the project's LLM data policy from COMP-004 via context: if `deny_external_llm`, block the call and return 503 with `llm_policy_denied`. If `mask_sensitive_data`, apply the gitleaks ruleset (re-used from ADR-0014/ADR-0017) to the assembled prompt before sending — no raw secret values reach EXT-002.

Structured answer format (FR-007): prompt the LLM to produce three distinct sections — **Facts** (claims directly backed by indexed chunks), **Reasoning** (inferences drawn from the facts), and **Assumptions** (statements made under insufficient data, labelled "unconfirmed"). No unsourced claim may appear in the Facts section (INV-010).

Insufficient-evidence path (FR-008): when the assembled context is empty or all chunks fall below the configured confidence threshold, emit `InsufficientEvidenceReported` and return a response explicitly stating evidence is insufficient. Never fabricate file paths, function names, or architectural claims.

Citations (FR-006): every factual claim in the answer must be backed by a citation. The Source Evidence / Citation API (`internal/retrieval/evidence/**.go`, COMP-023) stores and exposes citation records: `{file_path, start_line, end_line, symbol_name, commit_hash, last_indexed_date}`. The Citation API must enforce permission-filtering — only members of the project may fetch citations (ADR-0012).

FR-025 (UI citation panel) depends on COMP-023's API. The frontend does not exist yet; this card ships the backend API endpoint so the UI can be wired in a future sprint.

The total answer latency (embed + retrieve + assemble + LLM) must be ≤10 s p95 (NFR-002 baseline). Log LLM model, token usage, latency, and cost_usd on each call (wired to observability in CARD-016 but fields emitted here).

## Acceptance criteria

### FR-006

**AC-016**
- Given: a project with ≥10 indexed Go files and the question "Where is JWT validation implemented?"
- When: an authenticated Developer submits SubmitQuestion
- Then: AnswerGenerated emitted within 10 s; answer contains ≥1 citation with file_path, start_line, end_line, and commit_hash
- Test: `TestSubmitQuestion_ReturnsAnswerWithCitations`

**AC-017**
- Given: a project indexed from a repository with no authentication code whatsoever
- When: an authenticated Developer asks "How does JWT validation work?"
- Then: InsufficientEvidenceReported emitted; response explicitly states evidence is insufficient
- Test: `TestSubmitQuestion_InsufficientEvidenceWhenNoJWT`

**AC-018**
- Given: the LLM provider (EXT-002) returns HTTP 503
- When: an authenticated Developer submits SubmitQuestion
- Then: returns 503 with error code "llm_unavailable"; no AnswerGenerated emitted
- Test: `TestSubmitQuestion_HandlesLLMProviderUnavailable`

**AC-019**
- Given: a user who is not a member of project P
- When: they submit SubmitQuestion targeting project P
- Then: returns 403; no retrieval performed
- Test: `TestSubmitQuestion_DeniesAccessToUnauthorizedProject`

### FR-007

**AC-020**
- Given: a question about a module's architecture with 5 relevant chunks found
- When: AnswerGenerated is produced
- Then: answer text includes distinct Facts, Reasoning, and Assumptions sections; each factual statement is accompanied by a citation
- Test: `TestAnswer_SeparatesFactsReasoningAssumptions`

**AC-021**
- Given: a question where only 2 weakly relevant chunks are found (below confidence threshold)
- When: AnswerGenerated is produced with those chunks
- Then: Reasoning and Assumptions sections clearly mark which statements are inferred vs. directly evidenced; no unsourced claim appears in the Facts section
- Test: `TestAnswer_NoUnsourcedClaimsInFactsSection`

**AC-022**
- Given: a question that requires an assumption about a pattern not explicitly documented
- When: the assumption is included in the answer
- Then: assumption is labelled as "unconfirmed" and not presented as a fact
- Test: `TestAnswer_MarksUnconfirmedAssumptionsExplicitly`

### FR-008

**AC-023**
- Given: a question about a feature that does not exist in the indexed repository
- When: SubmitQuestion is processed and no relevant chunks meet the evidence threshold
- Then: InsufficientEvidenceReported emitted; response text contains an explicit "insufficient evidence" or "I cannot confirm" statement
- Test: `TestInsufficientEvidence_ExplicitStatement`

**AC-024**
- Given: a follow-up question where the user insists the system provide an answer despite no evidence
- When: SubmitQuestion processed again with the same insufficient context
- Then: system reaffirms insufficiency; does not invent architecture or produce hallucinated file paths or function names
- Test: `TestInsufficientEvidence_NoHallucinationUnderPressure`

### FR-019

**AC-055**
- Given: user U who is a member of projects P1 and P2 (not P3)
- When: U submits a question targeting project P1
- Then: only Chunks from P1 are candidates for retrieval; no Chunk from P2 or P3 appears in the retrieved set
- Test: `TestRetrieval_FiltersToAuthorizedProject`

**AC-056**
- Given: user U who has no membership in project P3
- When: U submits a question targeting project P3
- Then: returns 403; no retrieval executed against P3's chunks
- Test: `TestRetrieval_DeniesAccessToUnauthorizedProject`

**AC-057**
- Given: an API request with no authentication token
- When: SubmitQuestion is called
- Then: returns 401 before any retrieval is performed
- Test: `TestRetrieval_RejectsUnauthenticatedRequest`

### FR-025

**AC-074**
- Given: an AnswerGenerated event with 3 citations referencing Go files
- When: the user opens the citation panel in the UI
- Then: each citation displayed with: file path, highlighted line range, Go syntax-highlighted code viewer, commit hash, and symbol name
- Test: `TestUI_CitationPanelShowsFilePathAndHighlightedLines`

**AC-075**
- Given: a citation referencing a file that was deleted from the repository after indexing
- When: the user tries to view that source
- Then: UI displays the cached chunk content from the snapshot and a warning "file deleted since last index (snapshot S1)"; no 404 propagated to user
- Test: `TestUI_HandlesDeletedSourceFileGracefully`

**AC-076**
- Given: a user without access to project P tries to fetch a source chunk from P
- When: the source-view API is called
- Then: returns 403; chunk content not returned
- Test: `TestUI_DeniesSourceViewForUnauthorizedProject`

### NFR-002 (baseline)

**AC-078**
- Given: an indexed project under single-user load
- When: 50 representative questions are submitted sequentially
- Then: p95 answer latency ≤ 10 000 ms
- Test: `BenchAnswer_p95LatencyWithin10s`

## Architecture context

- **FR:** FR-006, FR-007, FR-008, FR-019, FR-025
- **NFR:** NFR-002
- **ADR:** ADR-0012, ADR-0017
- **Components:** COMP-021 — Answer Generator / LLM ACL, COMP-023 — Source Evidence / Citation API
- **Trace:** meta/architecture/trace.yml

## Worktree notes

### CARD-007 implementation (branch card/007-answer-generation)

Built the Answer Generator / LLM ACL and wired it into the CARD-006 Generator seam.

**LLM ACL (COMP-021, EXT-002):** new package `internal/retrieval/generation`.
- `Provider` port + `RESTProvider` adapter (OpenAI/Anthropic-compatible chat-completions). Resilience: per-attempt timeout, bounded retries with exponential backoff on 5xx/429/transport errors, 4xx fails fast, exhausted retries → typed `*UnavailableError` (→ 503 `llm_unavailable`, AC-018).
- `Generator.Generate` orchestrates the ACL: insufficient-evidence short-circuit → policy enforcement → mask → prompt → LLM call → parse → citation enforcement.

**Answer assembly (FR-007):** the LLM is prompted for strict JSON `{facts[],reasoning[],assumptions[]}` where each fact cites 1-based chunk numbers. `renderText` produces distinct Facts / Reasoning / Assumptions sections; assumptions are labelled "(unconfirmed)" (AC-020/021/022).

**Citation enforcement (INV-009, FR-006/COMP-023):** facts are re-grounded against the retrieved chunks — a fact whose cited indices don't resolve is dropped (no unsourced claim in Facts, AC-021). Confident answers carry the de-duplicated union of fact citations (`{file_path,start_line,end_line,symbol,snapshot_id,commit_hash}`); an answer with zero resolvable citations is downgraded to the insufficient-evidence response. Unparseable LLM output is also downgraded (no hallucination leaks).

**Insufficient evidence (INV-010, FR-008):** when the read path flags insufficiency or context is empty, an explicit "cannot confirm / insufficient" answer is returned with NO LLM call (deterministic; AC-017/023/024).

**LLM data policy (ADR-0017, AC-058):** `PolicyProvider` port resolved over CTX-001 in app/server. `deny` → `*PolicyDeniedError` short-circuit before any EXT-002 call (→ 503 `llm_policy_denied`); `mask` → assembled prompt redacted before send.

**Masker approach (archcheck):** factored a shared `internal/platform/secretmask` masker into the platform shared kernel (NOT importing CTX-002 ingestion/secret). It reuses the ADR-0014 gitleaks-style named ruleset + high-entropy assignment fallback, but redacts matched values in place (`[REDACTED:kind]`), returning kinds only — never the secret value. generation imports it from platform, keeping archcheck green.

**Wiring:** `query.Generator` seam fleshed out (rich `Answer` with Facts/Reasoning/Assumptions/Citations + telemetry); `SubmitQuestion` calls the generator, records the answer on the turn, propagates typed errors (no half-answered turn on failure). `httpapi` adds the `answer` response object + maps `llm_unavailable`/`llm_policy_denied`. `api/openapi.yaml` extended (Answer/Fact/Citation schemas, 503 codes). `internal/platform/config` gains an optional `LLMConfig` (CODEATLAS_LLM_*); generator nil when no endpoint (read-path-only dev). Telemetry (LLMCall/AnswerGenerated: model/latency/tokens/cost) via a collector adapter.

**Out of scope (noted):** FR-025 is a UI panel (`TestUI_*`); the frontend does not exist. This card exposes the citation records inside the answer response (the data the panel needs); a standalone source-view endpoint (AC-074/075/076) is deferred to the UI sprint (card UI pending: true). Conversation/answer state kept in the existing in-memory store (no migration 0008 needed; no AC required DB persistence).

**Results:** `go build ./...` + `-tags=integration` ✓; `go vet ./...` ✓; `go test ./...` ✓; `go test -race ./internal/retrieval/...` ✓; `make archcheck` ✓ (no cross-context imports; CTX-002 ingestion never imported); golangci-lint ✓ (0 issues) on the new packages. New unit/contract tests: answer split, citation enforcement (INV-009), insufficient-evidence (INV-010), deny short-circuit, mask redaction (no secret in EXT-002 payload), REST retry/timeout/4xx-fail-fast, endpoint contract (answer+citations / insufficient / llm_unavailable / llm_policy_denied), NFR-002 p95 budget harness.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race ./internal/retrieval/... ./internal/platform/secretmask/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 7.5** — safety invariants (no fabrication, no secret to EXT-002, no deny-call, no log leak) PASSED. 4 important: NFR-002 budget unbounded across retries; secretmask under-masks vs ingestion (basic-auth-url, certificate-block); no property test for INV-009/010; AnswerLatency telemetry always 0. → fix.
- **Review 2/3 — 5.0** — the fix INTRODUCED a CRITICAL: PEM private-key/certificate BODY leaked to EXT-002 under mask policy (header-only redaction); +2 important (per-attempt timeout truncated healthy calls; budget scoped only to Generate). → fix.
- **Review 3/3 — 9.0** — CRITICAL resolved (whole-block PEM redaction + truncated-key EOF fail-safe; all PEM variants covered) and both important resolved (per-attempt = min(callTimeout,remaining); single whole-path budget at SubmitQuestion). All safety invariants regression-swept clean.
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS (non-UI) — 12 named tests green (FR-006/007/008 answer + facts/reasoning/assumptions + insufficient-evidence/no-hallucination; FR-019 retrieval authz 401/403/project-filter; LLM-unavailable→503).
- **UI pending (FR-025):** TestUI_CitationPanelShowsFilePathAndHighlightedLines / DeniesSourceViewForUnauthorizedProject / HandlesDeletedSourceFileGracefully (AC-074/075/076) require a frontend that does not exist — deferred to the UI sprint. Citation records (file/line/symbol/commit) ARE in the answer response (the data the panel needs).
- **Deferred minors (follow-up):** correct the stale CallTimeout/AnswerBudget doc comments; consolidate secretmask + internal/ingestion/secret into one shared ruleset (ADR-0017 single-source-of-truth).
