// This file is the pgx-backed persistence adapter for the aggregate and runs
// (migration 0009): it saves EvaluationSets and their questions, rehydrates them
// for a run, and persists a run with its per-question results — writing the
// EvaluationStarted / EvaluationCompleted events into the shared outbox in the
// SAME transaction as the rows (ADR-0011, no dual write).
//
// NFR-007: this context imports only internal/platform (the shared kernel) and
// its own packages. The retrieval/generation pipeline is reached via the
// runner.AnswerService port, wired in the composition root — never imported here.

package evaluation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	evtevents "github.com/adverax/codeatlas/internal/evaluation/events"
	"github.com/adverax/codeatlas/internal/evaluation/runner"
	"github.com/adverax/codeatlas/internal/evaluation/set"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// ErrSetNotFound is returned when a set cannot be loaded by id.
var ErrSetNotFound = errors.New("evaluation: evaluation set not found")

// PgStore is the pgx-backed persistence adapter over the migration-0009 tables
// and the shared outbox.
type PgStore struct {
	pool *pgxpool.Pool
}

// NewPgStore builds a store over the shared connection pool.
func NewPgStore(pool *pgxpool.Pool) *PgStore { return &PgStore{pool: pool} }

// sourceJSON is the JSONB shape stored for an expected source.
type sourceJSON struct {
	Kind      string `json:"kind"`
	Reference string `json:"reference"`
}

// SaveSet persists an EvaluationSet and its questions, emitting an
// EvaluationQuestionAdded (EVT-017) outbox event per question in the same
// transaction (ADR-0011). It is an upsert on the set row so the command path can
// add questions incrementally.
func (s *PgStore) SaveSet(ctx context.Context, es set.EvaluationSet) (err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("evaluation: begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()

	if _, err = tx.Exec(ctx, `
		INSERT INTO evaluation_sets (id, project_id, name, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, updated_at = EXCLUDED.updated_at`,
		es.ID, es.ProjectID, es.Name, es.CreatedAt, es.UpdatedAt); err != nil {
		return fmt.Errorf("evaluation: upsert set: %w", err)
	}

	for _, q := range es.Questions() {
		srcs := make([]sourceJSON, 0, len(q.ExpectedSources()))
		refs := make([]string, 0, len(q.ExpectedSources()))
		for _, src := range q.ExpectedSources() {
			srcs = append(srcs, sourceJSON{Kind: string(src.Kind), Reference: src.Reference})
			refs = append(refs, src.Reference)
		}
		srcJSON, mErr := json.Marshal(srcs)
		if mErr != nil {
			return fmt.Errorf("evaluation: marshal expected sources: %w", mErr)
		}
		factsJSON, mErr := json.Marshal(nonNil(q.ExpectedFacts))
		if mErr != nil {
			return fmt.Errorf("evaluation: marshal expected facts: %w", mErr)
		}
		// RETURNING id yields a row only when the INSERT actually happened; an
		// existing question hits ON CONFLICT DO NOTHING and returns no rows. We emit
		// EVT-017 ONLY for newly-inserted questions so a repeated SaveSet of the same
		// set does not re-publish EvaluationQuestionAdded for every pre-existing
		// question (dual-publish).
		var insertedID string
		if scanErr := tx.QueryRow(ctx, `
			INSERT INTO evaluation_questions
				(id, set_id, prompt, expected_sources, expected_facts, expects_no_answer)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO NOTHING
			RETURNING id`,
			q.ID, es.ID, q.Prompt, srcJSON, factsJSON, q.ExpectsNoAnswer).Scan(&insertedID); scanErr != nil {
			if errors.Is(scanErr, pgx.ErrNoRows) {
				continue // question already persisted; do not re-emit EVT-017
			}
			err = fmt.Errorf("evaluation: insert question: %w", scanErr)
			return err
		}

		evt, eErr := evtevents.EvaluationQuestionAdded(evtevents.QuestionAddedPayload{
			EvaluationSetID: es.ID,
			QuestionID:      q.ID,
			QuestionText:    q.Prompt,
			ExpectedSources: refs,
			ExpectedFacts:   nonNil(q.ExpectedFacts),
			AddedAt:         time.Now().UTC(),
		})
		if eErr != nil {
			return eErr
		}
		if err = platformevents.Write(ctx, tx, evt); err != nil {
			return err
		}
	}

	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("evaluation: commit tx: %w", err)
	}
	return nil
}

// LoadSet rehydrates an EvaluationSet (with its questions) by id.
func (s *PgStore) LoadSet(ctx context.Context, id string) (set.EvaluationSet, error) {
	var (
		projectID, name      string
		createdAt, updatedAt time.Time
	)
	err := s.pool.QueryRow(ctx,
		`SELECT project_id, name, created_at, updated_at FROM evaluation_sets WHERE id = $1`, id).
		Scan(&projectID, &name, &createdAt, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return set.EvaluationSet{}, ErrSetNotFound
	}
	if err != nil {
		return set.EvaluationSet{}, fmt.Errorf("evaluation: load set: %w", err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id, prompt, expected_sources, expected_facts, expects_no_answer
		FROM evaluation_questions WHERE set_id = $1 ORDER BY created_at, id`, id)
	if err != nil {
		return set.EvaluationSet{}, fmt.Errorf("evaluation: load questions: %w", err)
	}
	defer rows.Close()

	var questions []set.Question
	for rows.Next() {
		var (
			qID, prompt     string
			srcRaw, factRaw []byte
			expectsNoAnswer bool
		)
		if err := rows.Scan(&qID, &prompt, &srcRaw, &factRaw, &expectsNoAnswer); err != nil {
			return set.EvaluationSet{}, fmt.Errorf("evaluation: scan question: %w", err)
		}
		var srcs []sourceJSON
		if err := json.Unmarshal(srcRaw, &srcs); err != nil {
			return set.EvaluationSet{}, fmt.Errorf("evaluation: unmarshal sources: %w", err)
		}
		expected := make([]set.ExpectedSource, 0, len(srcs))
		for _, sj := range srcs {
			expected = append(expected, set.ExpectedSource{Kind: set.SourceKind(sj.Kind), Reference: sj.Reference})
		}
		var facts []string
		if len(factRaw) > 0 {
			if err := json.Unmarshal(factRaw, &facts); err != nil {
				return set.EvaluationSet{}, fmt.Errorf("evaluation: unmarshal facts: %w", err)
			}
		}
		opts := []set.QuestionOption{set.WithExpectedFacts(facts...)}
		if expectsNoAnswer {
			opts = append(opts, set.WithNoAnswerExpected())
		}
		q, qErr := set.NewQuestion(qID, prompt, expected, opts...)
		if qErr != nil {
			return set.EvaluationSet{}, fmt.Errorf("evaluation: rehydrate question %s: %w", qID, qErr)
		}
		questions = append(questions, q)
	}
	if err := rows.Err(); err != nil {
		return set.EvaluationSet{}, fmt.Errorf("evaluation: iterate questions: %w", err)
	}

	return set.Rehydrate(id, projectID, name, questions, createdAt, updatedAt), nil
}

// SaveRun persists a completed run (header + per-question results) and writes the
// EvaluationStarted and EvaluationCompleted events into the outbox, all in one
// transaction (ADR-0011).
func (s *PgStore) SaveRun(ctx context.Context, rr runner.RunResult) (err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("evaluation: begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()

	metricsJSON, err := json.Marshal(rr.Metrics)
	if err != nil {
		return fmt.Errorf("evaluation: marshal metrics: %w", err)
	}
	now := time.Now().UTC()
	if _, err = tx.Exec(ctx, `
		INSERT INTO evaluation_runs
			(id, set_id, project_id, status, partial, questions_total, questions_failed, metrics, started_at, completed_at)
		VALUES ($1, $2, $3, 'completed', $4, $5, $6, $7, $8, $8)`,
		rr.RunID, rr.SetID, rr.ProjectID, rr.Partial,
		rr.Metrics.QuestionsTotal, rr.Metrics.QuestionsFailed, metricsJSON, now); err != nil {
		return fmt.Errorf("evaluation: insert run: %w", err)
	}

	for _, q := range rr.Questions {
		retJSON, _ := json.Marshal(nonNil(q.RetrievedSources))
		citJSON, _ := json.Marshal(nonNil(q.CitedSources))
		factJSON, _ := json.Marshal(nonNil(q.AnswerFacts))
		if _, err = tx.Exec(ctx, `
			INSERT INTO evaluation_results
				(id, run_id, question_id, retrieved_sources, cited_sources, answer_text,
				 answer_facts, no_answer, latency_ms, embedding_cost_usd, failed, error)
			VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			rr.RunID, q.QuestionID, retJSON, citJSON, q.AnswerText, factJSON,
			q.NoAnswer, float64(q.Latency.Microseconds())/1000.0, q.EmbeddingCostUSD,
			q.Failed, q.Err); err != nil {
			return fmt.Errorf("evaluation: insert result: %w", err)
		}
	}

	if err = platformevents.Write(ctx, tx, rr.Started); err != nil {
		return err
	}
	if err = platformevents.Write(ctx, tx, rr.Completed); err != nil {
		return err
	}

	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("evaluation: commit tx: %w", err)
	}
	return nil
}

func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
