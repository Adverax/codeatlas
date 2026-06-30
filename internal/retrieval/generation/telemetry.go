package generation

import (
	"context"
	"time"
)

// Telemetry is the observability seam for the generation ACL (COMP-030, ADR-0009,
// NFR-009). It is satisfied by an adapter over the shared collector wired in
// app/server; primitive-typed methods keep this package from importing the
// observability library directly. A nil Telemetry is replaced by a no-op.
//
// LLMCall is emitted immediately before an EXT-002 call (AC-085); AnswerGenerated
// is emitted only after a successful generation (AC-072) — never on the
// LLM-unavailable, policy-denied, or insufficient-evidence paths.
type Telemetry interface {
	LLMCall(ctx context.Context, projectID, model string, maxTokens int, temperature float64, promptChars int)
	AnswerGenerated(ctx context.Context, projectID, questionID, model string, llmLatency, answerLatency time.Duration, tokenCount int, costUSD float64)
}

// noopTelemetry is used when no Telemetry is supplied.
type noopTelemetry struct{}

func (noopTelemetry) LLMCall(context.Context, string, string, int, float64, int) {}
func (noopTelemetry) AnswerGenerated(context.Context, string, string, string, time.Duration, time.Duration, int, float64) {
}
