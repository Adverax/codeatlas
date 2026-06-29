//go:build integration

package jobpg_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	ingevents "github.com/adverax/codeatlas/internal/ingestion/events"
	"github.com/adverax/codeatlas/internal/ingestion/job"
	"github.com/adverax/codeatlas/internal/ingestion/jobpg"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
	"github.com/adverax/codeatlas/internal/platform/migrate"
)

func connectDB(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("CODEATLAS_DB_DSN")
	if dsn == "" {
		t.Skip("CODEATLAS_DB_DSN not set; skipping jobpg integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := migrate.Up(ctx, pool, nil); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	return pool, ctx
}

// TestIntegration_CreateJob_IdempotentAndStartOutboxSameTx verifies, against a
// real PostgreSQL, that (1) CreateJob is idempotent on trigger_event_id and (2)
// StartJob writes the JobStarted event into the outbox in the same transaction as
// the state change (ADR-0011, no dual write).
func TestIntegration_CreateJob_IdempotentAndStartOutboxSameTx(t *testing.T) {
	pool, ctx := connectDB(t)
	store := jobpg.New(pool)

	projectID := uuid.NewString()
	triggerID := uuid.NewString()
	jobID := uuid.NewString()

	j, err := job.New(job.NewParams{
		ID: jobID, ProjectID: projectID, TriggerEventID: triggerID,
		TriggerReason: job.TriggerRepositoryConnected, RepositoryURL: "https://example.com/r.git",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := store.CreateJob(ctx, &j); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	// Second create for the same trigger is rejected as a duplicate.
	dup, _ := job.New(job.NewParams{
		ID: uuid.NewString(), ProjectID: projectID, TriggerEventID: triggerID,
		TriggerReason: job.TriggerRepositoryConnected,
	})
	if err := store.CreateJob(ctx, &dup); err != job.ErrDuplicateTrigger {
		t.Fatalf("duplicate CreateJob err = %v, want ErrDuplicateTrigger", err)
	}

	// Start the job; the JobStarted event must land in the outbox atomically.
	if err := j.Start("commitsha", time.Now()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	b := ingevents.NewBuilder(j.ID(), triggerID)
	started, _ := b.JobStarted(ingevents.JobStartedPayload{JobID: j.ID(), ProjectID: projectID})
	if _, err := store.StartJob(ctx, &j, started); err != nil {
		t.Fatalf("StartJob: %v", err)
	}

	var outboxCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = $2`,
		j.ID(), ingevents.TypeIngestionJobStarted).Scan(&outboxCount); err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	if outboxCount != 1 {
		t.Errorf("outbox JobStarted rows = %d, want 1", outboxCount)
	}
}

// TestIntegration_StateGuardsRejectLostClaim verifies the DB single-writer
// backstop (fix #4): once a job is terminal, a stale worker's StartJob/CompleteJob
// /FailJob affect zero rows and return job.ErrLostClaim (no event written), so a
// lapsed-claim re-queue can never produce a duplicate event series.
func TestIntegration_StateGuardsRejectLostClaim(t *testing.T) {
	pool, ctx := connectDB(t)
	store := jobpg.New(pool)

	projectID := uuid.NewString()
	triggerID := uuid.NewString()
	jobID := uuid.NewString()
	j, err := job.New(job.NewParams{
		ID: jobID, ProjectID: projectID, TriggerEventID: triggerID,
		TriggerReason: job.TriggerRepositoryConnected, RepositoryURL: "https://example.com/r.git",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := store.CreateJob(ctx, &j); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	// Worker A runs the job to completion.
	if err := j.Start("commitsha", time.Now()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	b := ingevents.NewBuilder(j.ID(), triggerID)
	started, _ := b.JobStarted(ingevents.JobStartedPayload{JobID: j.ID(), ProjectID: projectID})
	if _, err := store.StartJob(ctx, &j, started); err != nil {
		t.Fatalf("StartJob: %v", err)
	}
	snapID, err := store.CreateSnapshot(ctx, projectID, jobID, "commitsha")
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if _, err := j.Complete(snapID, time.Now()); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	completed, _ := b.JobCompleted(ingevents.JobCompletedPayload{JobID: j.ID(), ProjectID: projectID, SnapshotID: snapID})
	if err := store.CompleteJob(ctx, &j, completed); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	// Worker B (a lapsed-claim takeover) now tries to drive the SAME, already
	// terminal job. Every transition must report ErrLostClaim and write no event.
	failed, _ := b.JobFailed(ingevents.JobFailedPayload{JobID: j.ID(), ProjectID: projectID, ErrorMessage: "stale"})
	if err := store.FailJob(ctx, &j, failed); err != job.ErrLostClaim {
		t.Errorf("stale FailJob err = %v, want ErrLostClaim", err)
	}
	dupCompleted, _ := b.JobCompleted(ingevents.JobCompletedPayload{JobID: j.ID(), ProjectID: projectID, SnapshotID: snapID})
	if err := store.CompleteJob(ctx, &j, dupCompleted); err != job.ErrLostClaim {
		t.Errorf("stale CompleteJob err = %v, want ErrLostClaim", err)
	}

	// Exactly one completion event in the outbox; no duplicate / job_failed series.
	var completedCount, failedCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE aggregate_id=$1 AND event_type=$2`,
		j.ID(), ingevents.TypeIngestionJobCompleted).Scan(&completedCount); err != nil {
		t.Fatalf("query completed: %v", err)
	}
	if completedCount != 1 {
		t.Errorf("JobCompleted outbox rows = %d, want 1 (single writer)", completedCount)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE aggregate_id=$1 AND event_type=$2`,
		j.ID(), ingevents.TypeIngestionJobFailed).Scan(&failedCount); err != nil {
		t.Fatalf("query failed: %v", err)
	}
	if failedCount != 0 {
		t.Errorf("JobFailed outbox rows = %d, want 0 (job already completed)", failedCount)
	}
}

// TestIntegration_SaveOutcomeUniquePerFile verifies the (job_id, file_path) UNIQUE
// backstop + ON CONFLICT DO NOTHING: re-processing the same file records exactly
// one outcome row and does not re-emit its event.
func TestIntegration_SaveOutcomeUniquePerFile(t *testing.T) {
	pool, ctx := connectDB(t)
	store := jobpg.New(pool)

	projectID := uuid.NewString()
	triggerID := uuid.NewString()
	jobID := uuid.NewString()
	j, err := job.New(job.NewParams{
		ID: jobID, ProjectID: projectID, TriggerEventID: triggerID,
		TriggerReason: job.TriggerRepositoryConnected, RepositoryURL: "https://example.com/r.git",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := store.CreateJob(ctx, &j); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if err := j.Start("commitsha", time.Now()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	b := ingevents.NewBuilder(j.ID(), triggerID)
	started, _ := b.JobStarted(ingevents.JobStartedPayload{JobID: j.ID(), ProjectID: projectID})
	if _, err := store.StartJob(ctx, &j, started); err != nil {
		t.Fatalf("StartJob: %v", err)
	}

	outcome := job.FileOutcome{Path: "main.go", Outcome: job.OutcomeIndexed, Language: "go", ChunkCount: 1, ContentHash: "h1", RecordedAt: time.Now()}
	evt, _ := b.FileIndexed(ingevents.FileIndexedPayload{JobID: j.ID(), FilePath: "main.go"})
	for i := 0; i < 2; i++ {
		if err := store.SaveOutcome(ctx, j.ID(), outcome, []platformevents.Event{evt}); err != nil {
			t.Fatalf("SaveOutcome #%d: %v", i, err)
		}
	}

	var rows, events int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM ingestion_file_outcomes WHERE job_id=$1 AND file_path='main.go'`,
		j.ID()).Scan(&rows); err != nil {
		t.Fatalf("query outcomes: %v", err)
	}
	if rows != 1 {
		t.Errorf("outcome rows = %d, want 1 (UNIQUE job_id,file_path)", rows)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE aggregate_id=$1 AND event_type=$2`,
		j.ID(), ingevents.TypeFileIndexed).Scan(&events); err != nil {
		t.Fatalf("query events: %v", err)
	}
	if events != 1 {
		t.Errorf("FileIndexed outbox rows = %d, want 1 (no re-emit on conflict)", events)
	}
}

// TestIntegration_CompletedJobRequiresSnapshot verifies the INV-005 CHECK
// constraint: the database rejects a completed job with a NULL snapshot_id.
func TestIntegration_CompletedJobRequiresSnapshot(t *testing.T) {
	pool, ctx := connectDB(t)
	id := uuid.NewString()
	_, err := pool.Exec(ctx, `
INSERT INTO ingestion_jobs (id, project_id, trigger_event_id, trigger_reason, status)
VALUES ($1, $2, $3, 'repository_connected', 'completed')`,
		id, uuid.NewString(), uuid.NewString())
	if err == nil {
		t.Fatal("expected INV-005 CHECK violation inserting completed job with NULL snapshot_id")
	}
}
