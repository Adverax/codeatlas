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

—
