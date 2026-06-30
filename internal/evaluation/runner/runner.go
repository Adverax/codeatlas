// Package runner is the Evaluation Runner (COMP-028) of the CTX-005 Quality
// Evaluation bounded context. It processes a RunEvaluation command (CMD-012):
// for each question in an EvaluationSet it drives the retrieval + generation
// pipeline, captures the retrieved/cited sources and the answer, and hands the
// per-question outcomes to the Metrics Calculator (COMP-029) to produce the
// EvaluationCompleted event (EVT-019, AC-061).
//
// NFR-007 (architecture conformance): the runner must NOT import another bounded
// context — in particular it must not import internal/retrieval. The pipeline is
// reached through the AnswerService PORT defined below; the production adapter
// that connects it to CTX-003 is wired in the composition root (app/server),
// never inside this context. This mirrors the seam CTX-003 itself used for the
// chunk store.
package runner

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/adverax/codeatlas/internal/evaluation/events"
	"github.com/adverax/codeatlas/internal/evaluation/metrics"
	"github.com/adverax/codeatlas/internal/evaluation/set"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// AnswerService is the PORT through which the runner reaches the retrieval +
// generation pipeline (CTX-003) without importing it (NFR-007). The production
// implementation is an adapter wired in app/server; tests pass a fake.
type AnswerService interface {
	// Answer runs the full pipeline for one question and returns what was
	// retrieved, what was cited, the asserted facts and whether it abstained. An
	// error (e.g. a retrieval timeout) isolates to that question (AC-064).
	Answer(ctx context.Context, req AnswerRequest) (AnswerResult, error)
}

// AnswerRequest is one question presented to the pipeline.
type AnswerRequest struct {
	ProjectID  string
	QuestionID string
	Question   string
}

// AnswerResult is what the pipeline produced for a question. Source references
// (retrieved/cited) must be in the same comparable form as the question's
// expected sources (file paths or chunk IDs) so the metrics calculator can
// compare them.
type AnswerResult struct {
	RetrievedSources []string
	CitedSources     []string
	AnswerText       string
	AnswerFacts      []string
	// NoAnswer is true when the pipeline abstained (insufficient evidence).
	NoAnswer bool
	// EmbeddingCostUSD is the embedding/LLM cost attributed to this question.
	EmbeddingCostUSD float64
}

// Observer is the observability seam for run telemetry. The composition root may
// wire it to the shared collector; tests and the default use a no-op. Keeping it
// a primitive-typed port avoids importing the observability library here.
type Observer interface {
	EvaluationStarted(ctx context.Context, runID, projectID string, questionCount int)
	QuestionEvaluated(ctx context.Context, runID, questionID string, latency time.Duration, failed bool)
	EvaluationCompleted(ctx context.Context, runID, projectID string, m metrics.Metrics)
}

type noopObserver struct{}

func (noopObserver) EvaluationStarted(context.Context, string, string, int)                 {}
func (noopObserver) QuestionEvaluated(context.Context, string, string, time.Duration, bool) {}
func (noopObserver) EvaluationCompleted(context.Context, string, string, metrics.Metrics)   {}

// DefaultPerQuestionTimeout bounds a single question's pipeline call when Options
// leaves PerQuestionTimeout unset (zero). Without a non-zero default an adapter
// that blocks forever would stall the whole run (only errors/panics are isolated),
// so New applies this value when none is given. It is a var so callers (and tests)
// can adjust the default; per-run overrides go through Options.PerQuestionTimeout.
var DefaultPerQuestionTimeout = 30 * time.Second

// Options tune the runner.
type Options struct {
	// PerQuestionTimeout bounds a single question's pipeline call so one slow
	// question cannot stall the whole run; a timeout records the question as failed
	// and the run continues (AC-064). Zero/unset applies DefaultPerQuestionTimeout
	// so a hung adapter can never block the run indefinitely.
	PerQuestionTimeout time.Duration
}

// Runner orchestrates an evaluation run. It is safe for concurrent use; each Run
// call is independent.
type Runner struct {
	answer AnswerService
	obs    Observer
	opts   Options
	now    func() time.Time
}

// New builds a Runner over the AnswerService port. obs may be nil (a no-op is
// used).
func New(answer AnswerService, obs Observer, opts Options) (*Runner, error) {
	if answer == nil {
		return nil, fmt.Errorf("runner: answer service is required")
	}
	if obs == nil {
		obs = noopObserver{}
	}
	if opts.PerQuestionTimeout <= 0 {
		opts.PerQuestionTimeout = DefaultPerQuestionTimeout
	}
	return &Runner{answer: answer, obs: obs, opts: opts, now: time.Now}, nil
}

// RunInput carries the run-level figures the evaluation context cannot derive
// itself (NFR-007): the indexing time measured by the ingestion pipeline and an
// optional caller-supplied run ID and triggering user.
type RunInput struct {
	// RunID identifies the run; generated when empty.
	RunID string
	// TriggeredByUserID is stamped on EvaluationStarted (EVT-018).
	TriggeredByUserID string
	// IndexingTimeMS is the index-build time reported by ingestion (FR-021).
	IndexingTimeMS float64
}

// QuestionResult is the captured outcome of one evaluated question.
type QuestionResult struct {
	QuestionID       string
	RetrievedSources []string
	CitedSources     []string
	AnswerText       string
	AnswerFacts      []string
	NoAnswer         bool
	Latency          time.Duration
	EmbeddingCostUSD float64
	// Failed and Err record a per-question failure (AC-064). A failed result is
	// excluded from the quality metrics but the run still completes.
	Failed bool
	Err    string
}

// RunResult is the outcome of a whole run: the per-question results, the computed
// metrics, and the EvaluationStarted / EvaluationCompleted events ready to be
// written to the outbox by the persistence adapter.
type RunResult struct {
	RunID     string
	SetID     string
	ProjectID string
	Metrics   metrics.Metrics
	Questions []QuestionResult
	Partial   bool

	Started   platformevents.Event
	Completed platformevents.Event
}

// Run executes the evaluation set through the pipeline (CMD-012).
//
//   - INV-013 (AC-062): an empty set returns ErrEvaluationSetEmpty and NO
//     EvaluationStarted is emitted.
//   - Per-question failures are isolated (AC-064): a question whose pipeline call
//     errors, times out or panics is recorded as failed and the run continues;
//     EvaluationCompleted is still emitted (Partial set) with the metrics computed
//     over the completed questions.
//   - EvaluationCompleted always carries the full FR-021 metrics suite (AC-061).
func (r *Runner) Run(ctx context.Context, s *set.EvaluationSet, in RunInput) (RunResult, error) {
	if s == nil {
		return RunResult{}, fmt.Errorf("runner: evaluation set is required")
	}
	// INV-013: refuse an empty set before any side effect (AC-062).
	if err := s.EnsureRunnable(); err != nil {
		return RunResult{}, err
	}

	runID := in.RunID
	if runID == "" {
		runID = uuid.NewString()
	}
	questions := s.Questions()

	startedEvt, err := events.EvaluationStarted(events.StartedPayload{
		EvaluationSetID:   s.ID,
		RunID:             runID,
		TriggeredByUserID: in.TriggeredByUserID,
		QuestionCount:     len(questions),
		StartedAt:         r.now().UTC(),
	})
	if err != nil {
		return RunResult{}, err
	}
	r.obs.EvaluationStarted(ctx, runID, s.ProjectID, len(questions))

	results := make([]QuestionResult, 0, len(questions))
	outcomes := make([]metrics.Outcome, 0, len(questions))
	partial := false

	for _, q := range questions {
		res := r.evaluateQuestion(ctx, s.ProjectID, q)
		if res.Failed {
			partial = true
		}
		r.obs.QuestionEvaluated(ctx, runID, q.ID, res.Latency, res.Failed)
		results = append(results, res)
		outcomes = append(outcomes, toOutcome(q, res))
	}

	m := metrics.Calculate(metrics.Inputs{
		Outcomes:       outcomes,
		IndexingTimeMS: in.IndexingTimeMS,
	})

	completedEvt, err := events.EvaluationCompleted(events.CompletedPayload{
		EvaluationSetID: s.ID,
		RunID:           runID,
		Partial:         partial,
		Metrics:         m,
		CompletedAt:     r.now().UTC(),
	})
	if err != nil {
		return RunResult{}, err
	}
	r.obs.EvaluationCompleted(ctx, runID, s.ProjectID, m)

	return RunResult{
		RunID:     runID,
		SetID:     s.ID,
		ProjectID: s.ProjectID,
		Metrics:   m,
		Questions: results,
		Partial:   partial,
		Started:   startedEvt,
		Completed: completedEvt,
	}, nil
}

// evaluateQuestion runs one question through the pipeline with failure isolation:
// a per-question deadline, error capture, and panic recovery (AC-064).
func (r *Runner) evaluateQuestion(ctx context.Context, projectID string, q set.Question) QuestionResult {
	res := QuestionResult{QuestionID: q.ID}

	qctx := ctx
	if r.opts.PerQuestionTimeout > 0 {
		var cancel context.CancelFunc
		qctx, cancel = context.WithTimeout(ctx, r.opts.PerQuestionTimeout)
		defer cancel()
	}

	start := r.now()
	ans, err := r.callAnswer(qctx, AnswerRequest{
		ProjectID:  projectID,
		QuestionID: q.ID,
		Question:   q.Prompt,
	})
	res.Latency = r.now().Sub(start)

	if err != nil {
		res.Failed = true
		res.Err = err.Error()
		return res
	}

	res.RetrievedSources = ans.RetrievedSources
	res.CitedSources = ans.CitedSources
	res.AnswerText = ans.AnswerText
	res.AnswerFacts = ans.AnswerFacts
	res.NoAnswer = ans.NoAnswer
	res.EmbeddingCostUSD = ans.EmbeddingCostUSD
	return res
}

// callAnswer invokes the port, converting a panic in a faulty adapter into an
// error so a single bad question cannot crash the whole run (AC-064).
func (r *Runner) callAnswer(ctx context.Context, req AnswerRequest) (res AnswerResult, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("runner: answer service panicked: %v", rec)
		}
	}()
	return r.answer.Answer(ctx, req)
}

// toOutcome projects a question (the ground truth) plus its result (the actual)
// into the metrics calculator's input shape.
func toOutcome(q set.Question, res QuestionResult) metrics.Outcome {
	return metrics.Outcome{
		Failed:            res.Failed,
		ExpectsNoAnswer:   q.ExpectsNoAnswer,
		PredictedNoAnswer: res.NoAnswer,
		ExpectedSources:   q.ExpectedSourceRefs(),
		RetrievedSources:  res.RetrievedSources,
		CitedSources:      res.CitedSources,
		ExpectedFacts:     q.ExpectedFacts,
		AnswerFacts:       res.AnswerFacts,
		LatencyMS:         float64(res.Latency.Microseconds()) / 1000.0,
		EmbeddingCostUSD:  res.EmbeddingCostUSD,
	}
}
