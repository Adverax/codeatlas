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

—
