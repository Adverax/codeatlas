# CARD-015: Quality Evaluation context

**Status:** in_progress
**Priority:** P3
**Category:** feature
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/015-quality-evaluation
**Worktree:** ../codeatlas-card-015
**Source:** meta/architecture/handoff.md#increment-4
**Depends on:** CARD-007
**Review score:** —
**Started:** 2026-06-30T12:08:00Z
**Closed:** —
**Actual:** —
**Merge commit:** —
**Blocked by:** —

## What to implement

Implement the Quality Evaluation bounded context (CTX-005) with three components: Evaluation Set Manager, Evaluation Runner, and Metrics Calculator.

The **Evaluation Set Manager** (`internal/evaluation/set/**.go`, COMP-027) handles `AddEvaluationQuestion` and `CreateEvaluationSet` commands. Each question must have at least one `expected_source` (a file path or chunk reference) — questions without expected sources are rejected with 422 (INV-014, AC-090). An `EvaluationSet` is project-scoped and must contain ≥30 questions before `RunEvaluation` is accepted (AC-062, INV-013).

The **Evaluation Runner** (`internal/evaluation/runner/**.go`, COMP-028) processes `RunEvaluation` commands. For each question in the set, it calls the full retrieval + generation pipeline (CARD-006/CARD-007 components) and captures: retrieved chunks, their rank, whether the expected source appeared in the retrieved set, the generated answer text, and latency. Per-question failures are isolated — a retrieval timeout for question 15 records it as failed and evaluation continues for the remaining questions (AC-064). Emit `EvaluationCompleted` with partial results when any question fails.

The **Metrics Calculator** (`internal/evaluation/metrics/**.go`, COMP-029) aggregates per-question results into the full metrics suite required by FR-021: `retrieval_precision`, `retrieval_recall`, `answer_groundedness`, `citation_accuracy`, `hallucination_rate`, `no_answer_accuracy`, `avg_latency_ms`, `indexing_time_ms`, `embedding_cost_usd`. All metrics must appear in the `EvaluationCompleted` event (INV-013, AC-061).

`RunEvaluation` on an empty set must return 409 with `evaluation_set_empty` (AC-062). `EvaluationStarted` must not be emitted for empty sets.

## Acceptance criteria

### FR-021

**AC-061**
- Given: an EvaluationSet with 30 questions each having ≥1 expected_source
- When: RunEvaluation is submitted
- Then: EvaluationCompleted emitted containing retrieval_precision, retrieval_recall, answer_groundedness, citation_accuracy, hallucination_rate, no_answer_accuracy, avg_latency_ms, indexing_time_ms, embedding_cost_usd
- Test: `TestEvaluation_ProducesAllRequiredMetrics`

**AC-062**
- Given: an EvaluationSet with 0 questions
- When: RunEvaluation is submitted
- Then: returns 409 with error code "evaluation_set_empty"; EvaluationStarted not emitted
- Test: `TestEvaluation_RejectsEmptySet`

**AC-063**
- Given: an EvaluationSet with exactly 30 questions (MVP minimum per §21.4)
- When: RunEvaluation is submitted
- Then: evaluation runs successfully; all 30 questions processed
- Test: `TestEvaluation_AcceptsMinimumQuestionCount`

**AC-064**
- Given: an evaluation run where question 15 fails due to a retrieval timeout
- When: the run processes it
- Then: question 15 recorded as failed; remaining 29 questions evaluated normally; EvaluationCompleted emitted with partial results
- Test: `TestEvaluation_ContinuesOnPerQuestionFailure`

**AC-090**
- Given: AddEvaluationQuestion submitted with an empty expected_sources list
- When: the command is processed
- Then: returns 422 with error code "expected_source_required"; EvaluationQuestionAdded not emitted
- Test: `TestEvaluationQuestion_RequiresAtLeastOneExpectedSource`

## Architecture context

- **FR:** FR-021
- **NFR:** —
- **ADR:** —
- **Components:** COMP-027 — Evaluation Set Manager, COMP-028 — Evaluation Runner, COMP-029 — Metrics Calculator
- **Trace:** meta/architecture/trace.yml

## Worktree notes

Implemented CTX-005 Quality Evaluation under `internal/evaluation/` (new bounded
context). NFR-007 honoured: the context imports only `internal/platform` and its
own packages — the retrieval/generation pipeline is reached through the
`runner.AnswerService` PORT, never by importing `internal/retrieval`. Production
wiring of that port to CTX-003 belongs in the composition root (app/server) and
was intentionally left out so this card stays independent; `make archcheck`
stays green.

Layers:
- `set/` — EvaluationSet aggregate (AGG-006, COMP-027). INV-013 (`EnsureRunnable`
  rejects an empty set → `evaluation_set_empty`/409, AC-062) and INV-014
  (`NewQuestion`/`AddEvaluationQuestion`/`AddQuestion` reject a question with no
  expected source → `expected_source_required`/422, AC-090). Pure domain; typed
  `Error` carries API code+status. Property tests for both invariants.
- `runner/` — Evaluation Runner (COMP-028, CMD-012). Defines the AnswerService
  port; per-question failure isolation via per-question timeout + panic recovery
  (AC-064); emits EvaluationStarted (only for non-empty sets) and
  EvaluationCompleted (with `partial` flag).
- `metrics/` — Metrics Calculator (COMP-029). Full FR-021 suite
  (retrieval_precision/recall, answer_groundedness, citation_accuracy,
  hallucination_rate, no_answer_accuracy, avg_latency_ms, indexing_time_ms,
  embedding_cost_usd). Macro-averaged; failed and abstain-expected questions
  handled. Fixture test asserts hand-computed values.
- `events/` — EVT-017/018/019 outbox event constructors (metrics flattened into
  the EvaluationCompleted payload).
- `pgstore.go` — pgx adapter over migration 0009; writes EVT events into the
  shared outbox in the same tx (ADR-0011). Env-skipped integration test.

Migration `0009_evaluation` (up/down): evaluation_sets, evaluation_questions
(JSONB CHECK enforcing INV-014 at the DB boundary), evaluation_runs (metrics
JSONB), evaluation_results — all project-scoped.

No HTTP endpoint added (optional per card); error codes/status are modelled on
the domain `Error` so a future OpenAPI-first surface maps cleanly.

Gates: `go build ./...` + `-tags=integration` OK; `go test ./...` OK;
`go test -race ./internal/evaluation/...` OK; `go vet ./...` OK;
`make archcheck` OK. AC-061/062/063/064/090 covered by tests.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `-race ./internal/evaluation/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 7.0** — 0 critical. 3 important (metric correctness): groundedness/hallucination skewed when ExpectedFacts empty; SaveSet dual-publishes EVT-017; hallucination_rate was claim-level (1−groundedness) not answer-level + tautological fixture. → fix.
- **Review 2/3 — 8.5** — all resolved, crit 0, imp 0. Groundedness skips no-ground-truth; answer-level hallucination (hand-computed fixture); recall dedup; EVT-017 only on insert (in-tx); default per-question timeout. Formula-by-formula verified.
- **Severity gate:** 8.5 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-061/062/063/064/090 named tests green; INV-013/014 property-tested.
- **Deferred minors (follow-up):** align the hallucination-denominator doc (AnswerFacts>0 also required); document the AnswerService cooperative-cancellation contract; persist the real run started_at (currently = completed_at).
- **Note:** AnswerService port is wired to CTX-003 at the composition root (out of this card's package scope); migration 0009.
