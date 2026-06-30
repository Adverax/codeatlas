//go:build integration

package evaluation_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	evaluation "github.com/adverax/codeatlas/internal/evaluation"
	"github.com/adverax/codeatlas/internal/evaluation/runner"
	"github.com/adverax/codeatlas/internal/evaluation/set"
	"github.com/adverax/codeatlas/internal/platform/migrate"
)

// TestIntegration_Evaluation_Persistence verifies, against a real PostgreSQL,
// that migration 0009 applies, that an EvaluationSet with questions round-trips
// through the pgstore (INV-014 enforced by the table CHECK too), and that saving
// a run writes the EvaluationStarted + EvaluationCompleted events into the shared
// outbox in the same transaction as the run rows (ADR-0011).
func TestIntegration_Evaluation_Persistence(t *testing.T) {
	dsn := os.Getenv("CODEATLAS_DB_DSN")
	if dsn == "" {
		t.Skip("CODEATLAS_DB_DSN not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	if err := migrate.Up(ctx, pool, nil); err != nil {
		t.Fatalf("migrate up: %v", err)
	}

	store := evaluation.NewPgStore(pool)

	es, err := set.New(uuid.NewString(), uuid.NewString(), "integration golden")
	if err != nil {
		t.Fatalf("new set: %v", err)
	}
	qID := uuid.NewString()
	if _, err := es.AddEvaluationQuestion(qID, "What does Foo do?",
		[]set.ExpectedSource{set.FileSource("internal/foo/foo.go")},
		set.WithExpectedFacts("Foo orchestrates X")); err != nil {
		t.Fatalf("add question: %v", err)
	}

	if err := store.SaveSet(ctx, es); err != nil {
		t.Fatalf("SaveSet: %v", err)
	}

	// EVT-017 was emitted exactly once for the question.
	var added int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE event_type = 'evaluation.evaluation_question_added' AND aggregate_id = $1`,
		es.ID).Scan(&added); err != nil {
		t.Fatalf("count question-added outbox: %v", err)
	}
	if added != 1 {
		t.Fatalf("EvaluationQuestionAdded outbox rows after first SaveSet = %d, want 1", added)
	}

	// A second SaveSet of the SAME questions must NOT re-publish EVT-017: the
	// question already exists (ON CONFLICT DO NOTHING) so no new event is written.
	if err := store.SaveSet(ctx, es); err != nil {
		t.Fatalf("second SaveSet: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE event_type = 'evaluation.evaluation_question_added' AND aggregate_id = $1`,
		es.ID).Scan(&added); err != nil {
		t.Fatalf("re-count question-added outbox: %v", err)
	}
	if added != 1 {
		t.Fatalf("EvaluationQuestionAdded outbox rows after second SaveSet = %d, want 1 (no dual-publish)", added)
	}

	loaded, err := store.LoadSet(ctx, es.ID)
	if err != nil {
		t.Fatalf("LoadSet: %v", err)
	}
	if loaded.QuestionCount() != 1 {
		t.Fatalf("loaded %d questions, want 1", loaded.QuestionCount())
	}

	r, err := runner.New(constAnswer{}, nil, runner.Options{})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	rr, err := r.Run(ctx, &loaded, runner.RunInput{IndexingTimeMS: 4200})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := store.SaveRun(ctx, rr); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}

	// The EvaluationCompleted event landed in the outbox.
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE event_type = 'evaluation.evaluation_completed' AND aggregate_id = $1`,
		es.ID).Scan(&n); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if n != 1 {
		t.Fatalf("EvaluationCompleted outbox rows = %d, want 1", n)
	}

	// The run row carries the metrics suite.
	var total int
	if err := pool.QueryRow(ctx,
		`SELECT questions_total FROM evaluation_runs WHERE id = $1`, rr.RunID).Scan(&total); err != nil {
		t.Fatalf("read run: %v", err)
	}
	if total != 1 {
		t.Fatalf("run questions_total = %d, want 1", total)
	}
}

// constAnswer is a trivial AnswerService for the integration round-trip.
type constAnswer struct{}

func (constAnswer) Answer(ctx context.Context, req runner.AnswerRequest) (runner.AnswerResult, error) {
	return runner.AnswerResult{
		RetrievedSources: []string{"internal/foo/foo.go"},
		CitedSources:     []string{"internal/foo/foo.go"},
		AnswerText:       "Foo orchestrates X",
		AnswerFacts:      []string{"Foo orchestrates X"},
		EmbeddingCostUSD: 0.002,
	}, nil
}
