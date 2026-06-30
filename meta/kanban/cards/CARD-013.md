# CARD-013: Risk analysis + onboarding modes

**Status:** in_progress
**Priority:** P3
**Category:** feature
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/013-risk-analysis-onboarding
**Worktree:** ../codeatlas-card-013
**UI pending:** true
**Source:** meta/architecture/handoff.md#increment-3
**Depends on:** CARD-007
**Review score:** —
**Started:** 2026-06-30T12:08:00Z
**Closed:** —
**Actual:** —
**Merge commit:** —
**Blocked by:** —

## What to implement

Extend the Query & Conversation Service (`internal/retrieval/query/**.go`, COMP-017) and Answer Generator / LLM ACL (`internal/retrieval/generation/**.go`, COMP-021) with two specialized answer modes: architectural risk analysis and onboarding plan generation.

**Risk analysis mode** (FR-009): when the question is classified as a risk question (heuristic or explicit mode parameter), the retrieval strategy should prioritize: test files (or their absence), ADR files, error-handling patterns, observability wiring, and ownership boundary artifacts. The LLM is prompted to produce a structured risk list — each risk must be backed by at least one citation referencing a specific file path. Missing tests must be flagged as a risk citing the module directory (AC-026). Permission filtering applies: 403 for unauthorized users (AC-027).

**Onboarding plan mode** (FR-010): when the question is classified as an onboarding request, retrieve entry-point documents (`README.md`, `docker-compose.yml`, `Makefile`, `docs/`), key business-process files, and top-level directory structure chunks. The LLM is prompted to produce a step-by-step plan with ≥4 steps: how to run the project, what docs to read, which directories to study, questions to ask the team. Each step must cite ≥1 source. When no README or setup docs exist, the plan must explicitly note the absence and suggest team questions without fabricating setup steps (AC-029).

Both modes produce standard `AnswerGenerated` events with citations in the same format as CARD-007. No new event types are needed. The distinction is in the retrieval strategy and LLM prompt template. These are user-facing features — the frontend UI does not exist yet (UI pending).

## Acceptance criteria

### FR-009

**AC-025**
- Given: a project with a "payments" module having no test files and no ADR
- When: a Tech Lead asks "What are the architectural risks in the payments module?"
- Then: AnswerGenerated emitted; answer lists ≥2 identified risks each with at least one citation referencing a file path in the payments module
- Test: `TestRiskAnalysis_IdentifiesMissingTestsAndADR`

**AC-026**
- Given: a module with no test files indexed
- When: a risk question is asked about that module
- Then: answer explicitly includes "missing tests" as a risk, citing the module directory path as evidence
- Test: `TestRiskAnalysis_FlagsMissingTestsAsRisk`

**AC-027**
- Given: a user without access to project P
- When: they ask a risk question targeting project P
- Then: returns 403; no retrieval performed
- Test: `TestRiskAnalysis_DeniesUnauthorizedProject`

### FR-010

**AC-028**
- Given: a repository with README.md, docker-compose.yml, and Makefile indexed
- When: a New Developer asks "Generate an onboarding plan for a new developer"
- Then: AnswerGenerated emitted; answer includes ≥4 steps: how to run, what to read, directories to explore, recommended team questions; each step cites ≥1 source
- Test: `TestOnboarding_GeneratesPlanWithSteps`

**AC-029**
- Given: a repository with no README and no setup documentation indexed
- When: a New Developer requests an onboarding plan
- Then: AnswerGenerated emitted; answer explicitly notes absence of setup docs and suggests what to ask the team; does not fabricate setup steps
- Test: `TestOnboarding_HandlesNoReadmeGracefully`

## Architecture context

- **FR:** FR-009, FR-010
- **NFR:** —
- **ADR:** —
- **Components:** COMP-017 — Query & Conversation Service, COMP-021 — Answer Generator / LLM ACL
- **Trace:** meta/architecture/trace.yml

## Worktree notes

Implemented on branch `card/013-risk-onboarding`.

**What was built**
- New package `internal/retrieval/modes` (owned by this card): the `Mode`
  discriminator (`standard` / `risk` / `onboarding`), heuristic `Classify`,
  retrieval-shaping (`ShapeQuery`, `TopK`), the mode-specific generation system
  prompts (`SystemPrompt`), and pure predicates over retrieved chunks
  (`HasTestFile`, `HasSetupDoc`, `ModuleDir`). The package imports only
  `internal/retrieval/search` + stdlib, so it is a leaf both `query` and
  `generation` depend on without an import cycle (NFR-007 preserved).
- **Risk mode (FR-009):** retrieval is shaped toward tests/ADRs/error-handling/
  retries/idempotency/observability/ownership/migration artifacts; the LLM prompt
  asks for a list of risks, each a cited fact. A deterministic post-step
  (`query/mode_flows.go`) guarantees a "missing tests" risk citing the module
  directory when no test-file chunk was retrieved (AC-026) — not left to the LLM.
- **Onboarding mode (FR-010):** retrieval is shaped toward entry-point docs
  (README, docker-compose, Dockerfile, Makefile, docs/); the prompt asks for a
  >=4-step cited plan (run -> read -> study dirs -> business processes -> ask the
  team). A deterministic post-step guarantees an explicit "no setup docs — ask the
  team" note when no README/setup chunk was retrieved, without fabricating setup
  steps (AC-029).
- **Wiring (stable seam, additive):** `query.SubmitQuestionInput.Mode` +
  `GenerateInput.Mode`; the service resolves explicit-or-classified mode, shapes the
  retrieval query/TopK, passes the mode to the generator, and applies the
  mode-specific answer shaping. `generation.buildMessages` selects the system prompt
  by mode (one additive branch). Both modes reuse the existing pipeline,
  citation enforcement (INV-009) and insufficient-evidence path (INV-010)
  unchanged. **No edits to `internal/retrieval/rerank` or the policy adapter**
  (CARD-009 / CARD-011 coordination respected).
- **API (OpenAPI-first):** `api/openapi.yaml` extended with the optional `mode`
  request field (enum standard|risk|onboarding) and the echoed `mode` response
  field; `/api/projects/{id}/questions` stays the single auth-gated entry point. An
  unrecognized mode is a 400.

**Tests** (all green, `-race`, no infra): risk-with-evidence (AC-025/026),
onboarding plan with steps + no-README graceful (AC-028/029), 403 unauthorized with
no retrieval (AC-027), heuristic classification, and unit tests for the `modes`
package. Fakes used for the LLM provider and retriever; httpapi tests wire the REAL
query service + REAL generator end to end.

**Gates:** `go build ./...` OK, `go vet ./...` clean, `go test ./...` green,
`go test -race` on touched packages green, `make archcheck` OK.

**UI-PENDING (FR-025-style):** the risk-analysis and onboarding panels need a
frontend that does not yet exist. Only the BACKEND/API + cited data are delivered
here; the source-view / onboarding UI is deferred to the UI sprint.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race ./internal/retrieval/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 7.5** — INV-009/010 preserved (every injected risk/step cited; deterministic steps honest; authz untouched; 0 critical). 2 important: missing-tests risk over-asserted from retrieval absence; Classify substring misfired (risk↔asterisk, new dev↔new development). → fix.
- **Review 2/3 — 9.0** — resolved, crit 0, imp 0. Evidence-scoped risk wording; word-boundary classification; dir-citation correctness (empty ChunkID); broadened dedup; under-header text layout.
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-024..029 (risk identifies/flags + denies-unauthorized; onboarding plan + no-README graceful) named tests green; mode discriminator + unknown-mode 400.
- **UI pending (FR-025-style):** risk-analysis + onboarding UI panels need a frontend that does not exist — backend/API + cited data delivered; deferred to the UI sprint.
- **Deferred minors (follow-up):** tighten dedup needles to absence-phrasings (avoid suppressing the AC-026 dir citation on a coincidental "test coverage" mention); reword the ModuleDir "repository directory" comment (it's the chunks' common prefix).
