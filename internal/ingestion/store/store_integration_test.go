//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/embed"
	"github.com/adverax/codeatlas/internal/ingestion/store"
	"github.com/adverax/codeatlas/internal/platform/migrate"
)

func connectDB(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("CODEATLAS_DB_DSN")
	if dsn == "" {
		t.Skip("CODEATLAS_DB_DSN not set; skipping store integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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

func embeddedChunk(t *testing.T, projectID, content string) chunk.Chunk {
	t.Helper()
	c, err := chunk.New(chunk.Params{
		ProjectID: projectID, Content: content, Type: chunk.TypeText,
		FilePath: "f.txt", Language: "text", StartLine: 1, EndLine: 2,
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

// TestIntegration_SaveChunks_AtomicAndIdempotent verifies the SaveChunks contract:
// all chunks for a file are persisted in one transaction (atomic), a second call
// with the same chunks creates zero new rows (idempotent, NFR-006), and a call with
// an unembedded chunk is rejected before any DB write (INV-006 fail-fast).
func TestIntegration_SaveChunks_AtomicAndIdempotent(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)

	projectID := uuid.NewString()
	jobID := uuid.NewString()
	chunks := []chunk.Chunk{
		embeddedChunk(t, projectID, "chunk-alpha"),
		embeddedChunk(t, projectID, "chunk-beta"),
		embeddedChunk(t, projectID, "chunk-gamma"),
	}

	created, reused, err := s.SaveChunks(ctx, jobID, chunks)
	if err != nil {
		t.Fatalf("SaveChunks: %v", err)
	}
	if created != 3 || reused != 0 {
		t.Fatalf("first SaveChunks: created=%d reused=%d, want 3/0", created, reused)
	}
	if n, _ := s.CountChunksByJob(ctx, jobID); n != 3 {
		t.Fatalf("CountChunksByJob = %d, want 3", n)
	}

	// Idempotency: same chunks, new job — zero new rows, 3 reused.
	jobID2 := uuid.NewString()
	created2, reused2, err := s.SaveChunks(ctx, jobID2, chunks)
	if err != nil {
		t.Fatalf("second SaveChunks: %v", err)
	}
	if created2 != 0 || reused2 != 3 {
		t.Fatalf("second SaveChunks: created=%d reused=%d, want 0/3 (NFR-006)", created2, reused2)
	}
	if n, _ := s.CountChunksByProject(ctx, projectID); n != 3 {
		t.Fatalf("CountChunksByProject = %d, want 3 (zero duplicate rows)", n)
	}
	if n, _ := s.CountChunksByJob(ctx, jobID2); n != 3 {
		t.Fatalf("job2 CountChunksByJob = %d, want 3", n)
	}

	// INV-006 fail-fast: an unembedded chunk in the batch must be rejected before
	// any DB write — no state from a previous call is disturbed.
	rawChunk, _ := chunk.New(chunk.Params{ProjectID: projectID, Content: "no-embed", Type: chunk.TypeText,
		FilePath: "f.txt", Language: "text", StartLine: 1, EndLine: 1})
	jobID3 := uuid.NewString()
	_, _, err = s.SaveChunks(ctx, jobID3, []chunk.Chunk{chunks[0], rawChunk})
	if err == nil {
		t.Fatal("SaveChunks with unembedded chunk must return an error (INV-006)")
	}
	// Nothing committed for job3 (pre-validation aborted before tx open).
	if n, _ := s.CountChunksByJob(ctx, jobID3); n != 0 {
		t.Fatalf("job3 CountChunksByJob = %d, want 0 (pre-validation rollback)", n)
	}
}

// TestIntegration_StoreChunkAndReadBack stores a chunk+embedding in pgvector and
// reads the embedding back via the reuse lookup, then proves reuse (idempotent
// re-save) and the INV-006 audit (zero chunks without an embedding).
func TestIntegration_StoreChunkAndReadBack(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)

	projectID := uuid.NewString()
	jobID := uuid.NewString()
	c := embeddedChunk(t, projectID, "hello pgvector world")

	created, err := s.SaveChunk(ctx, jobID, c)
	if err != nil {
		t.Fatalf("SaveChunk: %v", err)
	}
	if !created {
		t.Fatal("first SaveChunk should report created=true")
	}

	vec, found, err := s.FindEmbedding(ctx, projectID, c.ContentHash())
	if err != nil {
		t.Fatalf("FindEmbedding: %v", err)
	}
	if !found {
		t.Fatal("stored chunk not found by content_hash")
	}
	if len(vec) != embed.Dim {
		t.Fatalf("read-back vector dim = %d, want %d", len(vec), embed.Dim)
	}

	// Re-saving the same content (e.g. a reindex under a new job) creates no new
	// chunk row (NFR-006) but links membership.
	jobID2 := uuid.NewString()
	created2, err := s.SaveChunk(ctx, jobID2, c)
	if err != nil {
		t.Fatalf("second SaveChunk: %v", err)
	}
	if created2 {
		t.Fatal("reindex SaveChunk should report created=false (reuse)")
	}

	n, err := s.CountChunksByProject(ctx, projectID)
	if err != nil {
		t.Fatalf("CountChunksByProject: %v", err)
	}
	if n != 1 {
		t.Fatalf("project chunk count = %d, want 1 (zero duplicate chunks)", n)
	}

	missing, err := s.CountChunksMissingEmbedding(ctx, jobID)
	if err != nil {
		t.Fatalf("CountChunksMissingEmbedding: %v", err)
	}
	if missing != 0 {
		t.Fatalf("%d chunks without an embedding, want 0 (INV-006)", missing)
	}

	if c1, _ := s.CountChunksByJob(ctx, jobID); c1 != 1 {
		t.Fatalf("job1 member count = %d, want 1", c1)
	}
	if c2, _ := s.CountChunksByJob(ctx, jobID2); c2 != 1 {
		t.Fatalf("job2 member count = %d, want 1", c2)
	}
}
