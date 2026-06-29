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
	if err := store.StartJob(ctx, &j, started); err != nil {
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
