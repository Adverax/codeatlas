// Package evaluation is the root of the CTX-005 Quality Evaluation bounded
// context (FR-021). It owns per-project evaluation datasets and the runs that
// measure RAG pipeline quality, organised as:
//
//   - set     — the EvaluationSet aggregate (AGG-006, COMP-027) and its
//     invariants INV-013 (a run needs a non-empty set) and INV-014 (each
//     question needs >=1 expected source).
//   - runner  — the Evaluation Runner (COMP-028, CMD-012). It drives each
//     question through the retrieval+generation pipeline via the
//     runner.AnswerService PORT and emits EvaluationStarted / EvaluationCompleted.
//   - metrics — the Metrics Calculator (COMP-029) producing the FR-021 suite
//     (retrieval precision/recall, groundedness, citation accuracy, hallucination
//     rate, no-answer accuracy, latency, indexing time, embedding cost).
//   - events  — the EVT-017/018/019 outbox event constructors.
//
// This root package additionally holds the pgx persistence adapter (pgstore.go)
// over migration 0009.
//
// Bounded-context isolation (ADR-0010, NFR-007): this context must not import
// another context's packages — in particular NOT internal/retrieval. It depends
// only on internal/platform (shared kernel) and the runner.AnswerService port it
// defines; the production wiring that connects that port to CTX-003 happens in
// the composition root (app/server), which may import both. Cross-context
// communication otherwise flows through the platform outbox/relay.
package evaluation
