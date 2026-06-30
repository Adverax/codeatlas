//go:build integration

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/embed"
	ingevents "github.com/adverax/codeatlas/internal/ingestion/events"
	"github.com/adverax/codeatlas/internal/ingestion/job"
	"github.com/adverax/codeatlas/internal/ingestion/store"
)

// embeddedChunkAt builds an embedded chunk for a specific file path (content drives
// the content_hash, so distinct content yields distinct chunk rows).
func embeddedChunkAt(t *testing.T, projectID, filePath, content string) chunk.Chunk {
	t.Helper()
	c, err := chunk.New(chunk.Params{
		ProjectID: projectID, Content: content, Type: chunk.TypeText,
		FilePath: filePath, Language: "text", StartLine: 1, EndLine: 2,
	})
	if err != nil {
		t.Fatalf("chunk.New: %v", err)
	}
	vec := embed.NewHashEmbedder()
	out, _ := vec.Embed(context.Background(), []string{content})
	embedded, err := c.Embed(out[0])
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	return embedded
}

// seedSnapshot inserts a completed job + its active snapshot so retention/prune and
// PreviousSnapshot can be exercised. createdAt drives the retention ordering.
func seedSnapshot(t *testing.T, pool *pgxpool.Pool, ctx context.Context, projectID, jobID, snapID, commit string, createdAt time.Time) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
INSERT INTO ingestion_jobs (id, project_id, trigger_event_id, trigger_reason, status, snapshot_id, commit_hash, created_at, completed_at)
VALUES ($1, $2, $3, 'reindex_triggered', 'completed', $4, $5, $6, $6)`,
		jobID, projectID, uuid.NewString(), snapID, commit, createdAt); err != nil {
		t.Fatalf("seed job: %v", err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO ingestion_snapshots (id, project_id, job_id, commit_hash, created_at)
VALUES ($1, $2, $3, $4, $5)`, snapID, projectID, jobID, commit, createdAt); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
}

func snapshotStatus(t *testing.T, pool *pgxpool.Pool, ctx context.Context, snapID string) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM ingestion_snapshots WHERE id=$1`, snapID).Scan(&status); err != nil {
		t.Fatalf("read snapshot status: %v", err)
	}
	return status
}

// TestIntegration_PruneStaleChunks_RemovesDeletedFileChunks covers CMD-014 /
// AC-041: when an older snapshot falls out of the retention window, chunks it
// solely references (a deleted file) are pruned, a StaleChunkPruned event is
// emitted, but chunks still shared with a retained snapshot are NOT deleted.
func TestIntegration_PruneStaleChunks_RemovesDeletedFileChunks(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)

	projectID := uuid.NewString()
	jobA, snapA := uuid.NewString(), uuid.NewString()
	jobB, snapB := uuid.NewString(), uuid.NewString()
	base := time.Now().UTC().Add(-time.Hour)

	// Snapshot S1 (older): a shared file + a file that is later deleted.
	seedSnapshot(t, pool, ctx, projectID, jobA, snapA, "c1", base)
	shared := embeddedChunkAt(t, projectID, "shared.go", "shared-body")
	deleted := embeddedChunkAt(t, projectID, "deleted.go", "deleted-body")
	if _, _, err := s.SaveChunks(ctx, jobA, []chunk.Chunk{shared, deleted}); err != nil {
		t.Fatalf("seed S1 chunks: %v", err)
	}

	// Snapshot S2 (newer): the shared file is carried forward; the deleted file is not.
	seedSnapshot(t, pool, ctx, projectID, jobB, snapB, "c2", base.Add(time.Minute))
	if n, err := s.CarryForwardFile(ctx, jobB, jobA, "shared.go"); err != nil || n != 1 {
		t.Fatalf("CarryForwardFile shared.go: n=%d err=%v, want 1/nil", n, err)
	}

	// Retain only the active snapshot (Keep=1) → S1 is pruned.
	stats, err := s.PruneStaleChunks(ctx, job.PruneParams{
		ProjectID: projectID, JobID: jobB, NewSnapshotID: snapB,
		TriggerEventID: uuid.NewString(), Keep: 1,
	})
	if err != nil {
		t.Fatalf("PruneStaleChunks: %v", err)
	}
	if stats.PrunedSnapshots != 1 || stats.PrunedChunks != 1 {
		t.Fatalf("stats = %+v, want PrunedSnapshots=1 PrunedChunks=1", stats)
	}

	// The deleted file's chunk is gone; the shared chunk (referenced by retained S2)
	// survives.
	if n, _ := s.CountChunksByProject(ctx, projectID); n != 1 {
		t.Errorf("project chunk count = %d, want 1 (deleted.go pruned, shared.go kept)", n)
	}
	if _, found, _ := s.FindEmbedding(ctx, projectID, shared.ContentHash()); !found {
		t.Error("shared.go chunk was deleted but is still referenced by retained S2")
	}
	if _, found, _ := s.FindEmbedding(ctx, projectID, deleted.ContentHash()); found {
		t.Error("deleted.go chunk was NOT pruned")
	}
	if got := snapshotStatus(t, pool, ctx, snapA); got != "pruned" {
		t.Errorf("S1 status = %q, want pruned", got)
	}
	if got := snapshotStatus(t, pool, ctx, snapB); got != "active" {
		t.Errorf("S2 status = %q, want active", got)
	}

	// StaleChunkPruned event emitted via the outbox.
	var evtCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE event_type=$1 AND correlation_id=$2`,
		ingevents.TypeStaleChunkPruned, jobB).Scan(&evtCount); err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	if evtCount != 1 {
		t.Errorf("StaleChunkPruned events = %d, want 1", evtCount)
	}

	// Idempotent: a second prune with the same window removes nothing further.
	stats2, err := s.PruneStaleChunks(ctx, job.PruneParams{
		ProjectID: projectID, JobID: jobB, NewSnapshotID: snapB,
		TriggerEventID: uuid.NewString(), Keep: 1,
	})
	if err != nil {
		t.Fatalf("second PruneStaleChunks: %v", err)
	}
	if stats2.PrunedSnapshots != 0 || stats2.PrunedChunks != 0 {
		t.Errorf("second prune stats = %+v, want zero (idempotent)", stats2)
	}
}

// TestIntegration_PruneStaleChunks_RetentionWindow covers ADR-0018 bounded
// retention: with Keep=2 and three snapshots, only the oldest snapshot (and the
// chunks it solely references) is pruned.
func TestIntegration_PruneStaleChunks_RetentionWindow(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)

	projectID := uuid.NewString()
	base := time.Now().UTC().Add(-time.Hour)
	type snap struct{ job, id, content string }
	snaps := []snap{
		{uuid.NewString(), uuid.NewString(), "body-1"},
		{uuid.NewString(), uuid.NewString(), "body-2"},
		{uuid.NewString(), uuid.NewString(), "body-3"},
	}
	for i, sp := range snaps {
		seedSnapshot(t, pool, ctx, projectID, sp.job, sp.id, "c", base.Add(time.Duration(i)*time.Minute))
		c := embeddedChunkAt(t, projectID, "file.go", sp.content) // distinct content per snapshot
		if _, _, err := s.SaveChunks(ctx, sp.job, []chunk.Chunk{c}); err != nil {
			t.Fatalf("seed chunk %d: %v", i, err)
		}
	}

	stats, err := s.PruneStaleChunks(ctx, job.PruneParams{
		ProjectID: projectID, JobID: snaps[2].job, NewSnapshotID: snaps[2].id,
		TriggerEventID: uuid.NewString(), Keep: 2,
	})
	if err != nil {
		t.Fatalf("PruneStaleChunks: %v", err)
	}
	if stats.PrunedSnapshots != 1 || stats.PrunedChunks != 1 {
		t.Fatalf("stats = %+v, want 1 snapshot / 1 chunk pruned (oldest only)", stats)
	}
	if n, _ := s.CountChunksByProject(ctx, projectID); n != 2 {
		t.Errorf("project chunk count = %d, want 2 (kept the 2 most recent)", n)
	}
	if got := snapshotStatus(t, pool, ctx, snaps[0].id); got != "pruned" {
		t.Errorf("oldest snapshot status = %q, want pruned", got)
	}
	for _, sp := range snaps[1:] {
		if got := snapshotStatus(t, pool, ctx, sp.id); got != "active" {
			t.Errorf("retained snapshot %s status = %q, want active", sp.id, got)
		}
	}
}

// TestIntegration_PreviousSnapshotAndCarryForwardAll covers the incremental
// baseline lookup (FR-014) and the same-commit fast path: PreviousSnapshot returns
// the latest completed snapshot, and CarryForwardAll mirrors all of its chunks into
// a new job's snapshot without creating new chunk rows (NFR-006).
func TestIntegration_PreviousSnapshotAndCarryForwardAll(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)

	projectID := uuid.NewString()
	jobA, snapA := uuid.NewString(), uuid.NewString()
	seedSnapshot(t, pool, ctx, projectID, jobA, snapA, "commit-1", time.Now().UTC().Add(-time.Minute))
	chunks := []chunk.Chunk{
		embeddedChunkAt(t, projectID, "a.go", "alpha"),
		embeddedChunkAt(t, projectID, "b.go", "beta"),
	}
	if _, _, err := s.SaveChunks(ctx, jobA, chunks); err != nil {
		t.Fatalf("seed chunks: %v", err)
	}

	newJob := uuid.NewString()
	prev, found, err := s.PreviousSnapshot(ctx, projectID, newJob)
	if err != nil || !found {
		t.Fatalf("PreviousSnapshot: found=%v err=%v, want true/nil", found, err)
	}
	if prev.JobID != jobA || prev.CommitHash != "commit-1" {
		t.Fatalf("PreviousSnapshot = %+v, want jobA/commit-1", prev)
	}

	// Same-commit fast path: carry every chunk forward into the new job.
	linked, err := s.CarryForwardAll(ctx, newJob, prev.JobID)
	if err != nil || linked != 2 {
		t.Fatalf("CarryForwardAll: linked=%d err=%v, want 2/nil", linked, err)
	}
	if n, _ := s.CountChunksByJob(ctx, newJob); n != 2 {
		t.Errorf("new job member count = %d, want 2 (mirrors prior snapshot)", n)
	}
	if n, _ := s.CountChunksByProject(ctx, projectID); n != 2 {
		t.Errorf("project chunk count = %d, want 2 (zero new rows, NFR-006)", n)
	}
}
