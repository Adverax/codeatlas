package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/evaluation/set"
)

// fakeAnswerService is a configurable in-memory AnswerService (the CTX-003 port)
// so the runner can be exercised without the retrieval pipeline or infra.
type fakeAnswerService struct {
	// byQuestion maps a question prompt to the canned result/error.
	results map[string]AnswerResult
	errs    map[string]error
	panics  map[string]bool
	calls   int
}

func (f *fakeAnswerService) Answer(ctx context.Context, req AnswerRequest) (AnswerResult, error) {
	f.calls++
	if f.panics[req.Question] {
		panic("boom: simulated adapter fault")
	}
	if err, ok := f.errs[req.Question]; ok {
		return AnswerResult{}, err
	}
	if res, ok := f.results[req.Question]; ok {
		return res, nil
	}
	// Default: a perfectly-cited answer echoing the question id as its source.
	return AnswerResult{
		RetrievedSources: []string{req.QuestionID},
		CitedSources:     []string{req.QuestionID},
		AnswerText:       "answer to " + req.Question,
		AnswerFacts:      []string{"fact:" + req.QuestionID},
		EmbeddingCostUSD: 0.001,
	}, nil
}

func buildSet(t *testing.T, n int) *set.EvaluationSet {
	t.Helper()
	s, err := set.New("set-1", "proj-1", "golden")
	if err != nil {
		t.Fatalf("New set: %v", err)
	}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("q-%d", i)
		if _, err := s.AddEvaluationQuestion(id, fmt.Sprintf("question %d", i),
			[]set.ExpectedSource{set.FileSource(id)},
			set.WithExpectedFacts("fact:"+id)); err != nil {
			t.Fatalf("add question %d: %v", i, err)
		}
	}
	return &s
}

func newRunner(t *testing.T, svc AnswerService, opts Options) *Runner {
	t.Helper()
	r, err := New(svc, nil, opts)
	if err != nil {
		t.Fatalf("New runner: %v", err)
	}
	return r
}

// AC-062: RunEvaluation on an empty set returns the evaluation_set_empty error
// and EvaluationStarted is NOT emitted.
func TestEvaluation_RejectsEmptySet(t *testing.T) {
	s := buildSet(t, 0)
	r := newRunner(t, &fakeAnswerService{}, Options{})

	res, err := r.Run(context.Background(), s, RunInput{})
	if !errors.Is(err, set.ErrEvaluationSetEmpty) {
		t.Fatalf("err = %v, want ErrEvaluationSetEmpty", err)
	}
	if code, ok := set.Code(err); !ok || code != "evaluation_set_empty" {
		t.Fatalf("code = %q, %v; want evaluation_set_empty", code, ok)
	}
	// No EvaluationStarted / EvaluationCompleted events were produced.
	if res.Started.EventID != "" || res.Completed.EventID != "" {
		t.Fatalf("events emitted for empty set: started=%q completed=%q", res.Started.EventID, res.Completed.EventID)
	}
}

// AC-063: a set with exactly the MVP minimum (30) questions runs and all are
// processed.
func TestEvaluation_AcceptsMinimumQuestionCount(t *testing.T) {
	s := buildSet(t, set.MinimumRecommendedQuestions)
	svc := &fakeAnswerService{}
	r := newRunner(t, svc, Options{})

	res, err := r.Run(context.Background(), s, RunInput{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if svc.calls != set.MinimumRecommendedQuestions {
		t.Fatalf("answer service called %d times, want %d", svc.calls, set.MinimumRecommendedQuestions)
	}
	if len(res.Questions) != set.MinimumRecommendedQuestions {
		t.Fatalf("captured %d results, want %d", len(res.Questions), set.MinimumRecommendedQuestions)
	}
	if res.Metrics.QuestionsEvaluated != set.MinimumRecommendedQuestions || res.Metrics.QuestionsFailed != 0 {
		t.Fatalf("metrics accounting = %d eval / %d failed", res.Metrics.QuestionsEvaluated, res.Metrics.QuestionsFailed)
	}
	if res.Partial {
		t.Fatalf("run should not be partial when all questions succeed")
	}
}

// AC-061: EvaluationCompleted carries the full FR-021 metrics suite. We assert
// every required field is present in the serialised event payload.
func TestEvaluation_ProducesAllRequiredMetrics(t *testing.T) {
	s := buildSet(t, set.MinimumRecommendedQuestions)
	r := newRunner(t, &fakeAnswerService{}, Options{})

	res, err := r.Run(context.Background(), s, RunInput{IndexingTimeMS: 1234})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if res.Completed.EventType != "evaluation.evaluation_completed" {
		t.Fatalf("completed event type = %q", res.Completed.EventType)
	}
	if res.Started.EventType != "evaluation.evaluation_started" {
		t.Fatalf("started event type = %q", res.Started.EventType)
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(res.Completed.Payload, &payload); err != nil {
		t.Fatalf("unmarshal completed payload: %v", err)
	}
	required := []string{
		"retrieval_precision", "retrieval_recall", "answer_groundedness",
		"citation_accuracy", "hallucination_rate", "no_answer_accuracy",
		"avg_latency_ms", "indexing_time_ms", "embedding_cost_usd",
	}
	for _, k := range required {
		if _, ok := payload[k]; !ok {
			t.Errorf("EvaluationCompleted payload missing required metric %q", k)
		}
	}
	// The default fake cites each question's own expected source, so precision and
	// recall are perfect and the indexing time flows through.
	if res.Metrics.RetrievalPrecision != 1.0 || res.Metrics.RetrievalRecall != 1.0 {
		t.Errorf("precision/recall = %.3f/%.3f, want 1.0/1.0", res.Metrics.RetrievalPrecision, res.Metrics.RetrievalRecall)
	}
	if res.Metrics.IndexingTimeMS != 1234 {
		t.Errorf("indexing_time_ms = %v, want 1234", res.Metrics.IndexingTimeMS)
	}
}

// AC-064: a per-question failure (a retrieval timeout on question 15) is isolated
// — that question is recorded failed, the remaining questions are evaluated, and
// EvaluationCompleted is emitted with partial results.
func TestEvaluation_ContinuesOnPerQuestionFailure(t *testing.T) {
	s := buildSet(t, set.MinimumRecommendedQuestions)
	svc := &fakeAnswerService{
		errs: map[string]error{
			"question 15": context.DeadlineExceeded, // simulated retrieval timeout
		},
	}
	r := newRunner(t, svc, Options{})

	res, err := r.Run(context.Background(), s, RunInput{})
	if err != nil {
		t.Fatalf("Run returned error despite per-question isolation: %v", err)
	}
	if !res.Partial {
		t.Fatalf("run should be marked partial when a question fails")
	}
	if res.Completed.EventID == "" {
		t.Fatalf("EvaluationCompleted not emitted on partial run")
	}

	var failed int
	for _, q := range res.Questions {
		if q.Failed {
			failed++
			if q.QuestionID != "q-15" {
				t.Errorf("unexpected failed question %q", q.QuestionID)
			}
			if q.Err == "" {
				t.Errorf("failed question has no error recorded")
			}
		}
	}
	if failed != 1 {
		t.Fatalf("failed count = %d, want 1", failed)
	}
	if res.Metrics.QuestionsTotal != set.MinimumRecommendedQuestions ||
		res.Metrics.QuestionsEvaluated != set.MinimumRecommendedQuestions-1 ||
		res.Metrics.QuestionsFailed != 1 {
		t.Fatalf("accounting = total %d / eval %d / failed %d",
			res.Metrics.QuestionsTotal, res.Metrics.QuestionsEvaluated, res.Metrics.QuestionsFailed)
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(res.Completed.Payload, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if raw, ok := payload["partial"]; !ok || string(raw) != "true" {
		t.Errorf("completed payload partial = %s, want true", raw)
	}
}

// A panicking adapter is isolated to its question rather than crashing the run.
func TestEvaluation_IsolatesPanickingAnswerService(t *testing.T) {
	s := buildSet(t, 3)
	svc := &fakeAnswerService{panics: map[string]bool{"question 1": true}}
	r := newRunner(t, svc, Options{})

	res, err := r.Run(context.Background(), s, RunInput{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Metrics.QuestionsFailed != 1 || res.Metrics.QuestionsEvaluated != 2 {
		t.Fatalf("panic not isolated: eval %d / failed %d", res.Metrics.QuestionsEvaluated, res.Metrics.QuestionsFailed)
	}
}

// New rejects a nil answer service (the port is mandatory).
func TestNew_RequiresAnswerService(t *testing.T) {
	if _, err := New(nil, nil, Options{}); err == nil {
		t.Fatal("New(nil) should error")
	}
}

func TestRunner_PerQuestionTimeoutDoesNotLeak(t *testing.T) {
	// A slow service combined with a short per-question timeout records a failure
	// but the run still completes promptly.
	s := buildSet(t, 2)
	svc := slowService{delay: 50 * time.Millisecond}
	r := newRunner(t, svc, Options{PerQuestionTimeout: 5 * time.Millisecond})
	res, err := r.Run(context.Background(), s, RunInput{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Metrics.QuestionsFailed == 0 {
		t.Fatalf("expected timeouts to be recorded as failures")
	}
}

// slowService blocks until the context deadline, surfacing context errors.
type slowService struct{ delay time.Duration }

func (s slowService) Answer(ctx context.Context, _ AnswerRequest) (AnswerResult, error) {
	select {
	case <-time.After(s.delay):
		return AnswerResult{}, nil
	case <-ctx.Done():
		return AnswerResult{}, ctx.Err()
	}
}

// blockingService blocks forever unless its context is cancelled — it models an
// adapter that hangs (never returns).
type blockingService struct{}

func (blockingService) Answer(ctx context.Context, _ AnswerRequest) (AnswerResult, error) {
	<-ctx.Done()
	return AnswerResult{}, ctx.Err()
}

// TestRunner_DefaultTimeoutBoundsHungAdapter verifies that with Options{} (no
// explicit PerQuestionTimeout) a forever-blocking adapter is still bounded by the
// default deadline: the questions are recorded as failed and the run completes
// (partial) instead of hanging. The default is lowered for the test so it runs
// quickly while still exercising the zero-value defaulting path.
func TestRunner_DefaultTimeoutBoundsHungAdapter(t *testing.T) {
	orig := DefaultPerQuestionTimeout
	DefaultPerQuestionTimeout = 20 * time.Millisecond
	defer func() { DefaultPerQuestionTimeout = orig }()

	s := buildSet(t, 2)
	r := newRunner(t, blockingService{}, Options{}) // zero timeout → default applies

	done := make(chan struct{})
	var res RunResult
	var err error
	go func() {
		res, err = r.Run(context.Background(), s, RunInput{})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not complete; default per-question timeout did not bound the hung adapter")
	}
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Partial {
		t.Fatalf("run should be partial when every question times out")
	}
	if res.Metrics.QuestionsFailed != 2 || res.Metrics.QuestionsEvaluated != 0 {
		t.Fatalf("accounting = eval %d / failed %d, want 0/2",
			res.Metrics.QuestionsEvaluated, res.Metrics.QuestionsFailed)
	}
}
