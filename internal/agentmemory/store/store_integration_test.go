//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/adverax/codeatlas/internal/agentmemory/api"
	"github.com/adverax/codeatlas/internal/agentmemory/memory"
	"github.com/adverax/codeatlas/internal/agentmemory/service"
	"github.com/adverax/codeatlas/internal/agentmemory/store"
	"github.com/adverax/codeatlas/internal/platform/migrate"
)

func connectDB(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("CODEATLAS_DB_DSN")
	if dsn == "" {
		t.Skip("CODEATLAS_DB_DSN not set; skipping agent-memory store integration test")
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

// seedChunk inserts a minimal chunk row so the citation validator can confirm it.
// The embedding column is NOT NULL vector(1536); a zero vector suffices here.
func seedChunk(t *testing.T, ctx context.Context, pool *pgxpool.Pool, projectID string) string {
	t.Helper()
	id := uuid.NewString()
	lit := "[" + zeros(1536) + "]"
	_, err := pool.Exec(ctx, `
INSERT INTO ingestion_chunks
    (id, project_id, content_hash, file_path, chunk_type, content, embedding)
VALUES ($1, $2, $3, 'f.txt', 'text', 'body', $4::vector)`,
		id, projectID, uuid.NewString(), lit)
	if err != nil {
		t.Fatalf("seed chunk: %v", err)
	}
	return id
}

func zeros(n int) string {
	b := make([]byte, 0, n*2)
	for i := 0; i < n; i++ {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, '0')
	}
	return string(b)
}

// Round-trip: store an entry against a real chunk citation, query it back by type,
// and confirm idempotency (AC-067) and citation validation (INV-011).
func TestIntegration_AgentMemory_RoundTripAndIdempotent(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)
	svc := service.New(s, s)

	projectID := uuid.NewString()
	chunkID := seedChunk(t, ctx, pool, projectID)

	cmd := service.Command{
		ProjectID:  projectID,
		Type:       string(memory.TypeArchitectureDecision),
		Content:    "PostgreSQL chosen over MongoDB",
		Confidence: string(memory.ConfidenceHigh),
		ChunkIDs:   []string{chunkID},
	}

	first, err := svc.StoreAgentMemory(ctx, cmd)
	if err != nil {
		t.Fatalf("first store: %v", err)
	}
	if !first.Created {
		t.Fatal("first store should create")
	}

	// Idempotent re-store: no duplicate, updated_at refreshed.
	time.Sleep(5 * time.Millisecond)
	second, err := svc.StoreAgentMemory(ctx, cmd)
	if err != nil {
		t.Fatalf("second store: %v", err)
	}
	if second.Created {
		t.Fatal("re-store must be idempotent (AC-067)")
	}
	if second.Entry.ID() != first.Entry.ID() {
		t.Fatalf("identity changed on idempotent store")
	}

	// Retrieve by type.
	got, err := s.QueryMemories(ctx, api.Query{
		ProjectID: projectID,
		Types:     []memory.MemoryType{memory.TypeArchitectureDecision},
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(got))
	}
	if ids := got[0].ChunkIDs(); len(ids) != 1 || ids[0] != chunkID {
		t.Fatalf("citation round-trip mismatch: %v", ids)
	}
	if !second.Entry.UpdatedAt().After(first.Entry.UpdatedAt()) {
		t.Errorf("updated_at not refreshed: %v -> %v", first.Entry.UpdatedAt(), second.Entry.UpdatedAt())
	}
}

// INV-011: a citation that references a non-existent chunk is rejected.
func TestIntegration_AgentMemory_RejectsUnknownChunk(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)
	svc := service.New(s, s)

	projectID := uuid.NewString()
	_, err := svc.StoreAgentMemory(ctx, service.Command{
		ProjectID:  projectID,
		Type:       string(memory.TypeBusinessRule),
		Content:    "unconfirmed inference",
		Confidence: string(memory.ConfidenceHigh),
		ChunkIDs:   []string{uuid.NewString()}, // valid UUID, but no such chunk
	})
	if err == nil {
		t.Fatal("expected rejection for unknown chunk citation (INV-011)")
	}
}

// Re-storing identical content+source with a DIFFERENT memory_type updates the
// type in the DB so it agrees with the returned entry (latest store wins): the
// idempotency key excludes memory_type, so the conflict path must refresh it.
func TestIntegration_AgentMemory_ReStoreUpdatesMemoryType(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)
	svc := service.New(s, s)

	projectID := uuid.NewString()
	chunkID := seedChunk(t, ctx, pool, projectID)
	base := service.Command{
		ProjectID:  projectID,
		Content:    "the same confirmed fact",
		Confidence: string(memory.ConfidenceHigh),
		ChunkIDs:   []string{chunkID},
	}

	first := base
	first.Type = string(memory.TypeArchitectureDecision)
	if _, err := svc.StoreAgentMemory(ctx, first); err != nil {
		t.Fatalf("first store: %v", err)
	}

	second := base
	second.Type = string(memory.TypeBusinessRule) // same content+source, new type
	res, err := svc.StoreAgentMemory(ctx, second)
	if err != nil {
		t.Fatalf("second store: %v", err)
	}
	if res.Created {
		t.Fatal("re-store must be idempotent (AC-067)")
	}
	if res.Entry.Type() != memory.TypeBusinessRule {
		t.Fatalf("returned type = %q, want business_rule", res.Entry.Type())
	}

	got, err := s.QueryMemories(ctx, api.Query{ProjectID: projectID})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected exactly 1 entry, got %d", len(got))
	}
	if got[0].Type() != memory.TypeBusinessRule {
		t.Fatalf("persisted memory_type = %q, want business_rule (DB must match returned entry)", got[0].Type())
	}
}

// A confirmed re-store un-stales a previously-stale citation: after a chunk is
// pruned (citation marked stale) and then re-ingested + the fact re-stored, the
// citation must be live again (COMP-026).
func TestIntegration_AgentMemory_ReStoreUnStalesCitation(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)
	svc := service.New(s, s)

	projectID := uuid.NewString()
	chunkID := seedChunk(t, ctx, pool, projectID)
	cmd := service.Command{
		ProjectID:  projectID,
		Type:       string(memory.TypeConvention),
		Content:    "package layout follows the standard layout",
		Confidence: string(memory.ConfidenceHigh),
		ChunkIDs:   []string{chunkID},
	}
	if _, err := svc.StoreAgentMemory(ctx, cmd); err != nil {
		t.Fatalf("store: %v", err)
	}

	if _, err := s.MarkCitationsStale(ctx, []string{chunkID}); err != nil {
		t.Fatalf("mark stale: %v", err)
	}
	got, err := s.QueryMemories(ctx, api.Query{ProjectID: projectID})
	if err != nil {
		t.Fatalf("query after stale: %v", err)
	}
	if len(got) != 1 || got[0].HasFreshCitation() {
		t.Fatalf("citation should be stale after prune")
	}

	// Re-store the same fact (chunk re-ingested): the citation must be un-staled.
	if _, err := svc.StoreAgentMemory(ctx, cmd); err != nil {
		t.Fatalf("re-store: %v", err)
	}
	got, err = s.QueryMemories(ctx, api.Query{ProjectID: projectID})
	if err != nil {
		t.Fatalf("query after re-store: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(got))
	}
	if !got[0].HasFreshCitation() {
		t.Fatal("citation should be live again after a confirmed re-store")
	}
}

// Pruning a chunk marks its citations stale but retains the memory entry (COMP-026).
func TestIntegration_AgentMemory_MarkCitationsStale(t *testing.T) {
	pool, ctx := connectDB(t)
	s := store.New(pool)
	svc := service.New(s, s)

	projectID := uuid.NewString()
	chunkID := seedChunk(t, ctx, pool, projectID)
	if _, err := svc.StoreAgentMemory(ctx, service.Command{
		ProjectID:  projectID,
		Type:       string(memory.TypeKnownRisk),
		Content:    "single point of failure in the relay",
		Confidence: string(memory.ConfidenceHigh),
		ChunkIDs:   []string{chunkID},
	}); err != nil {
		t.Fatalf("store: %v", err)
	}

	n, err := s.MarkCitationsStale(ctx, []string{chunkID})
	if err != nil {
		t.Fatalf("mark stale: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 citation marked stale, got %d", n)
	}

	got, err := s.QueryMemories(ctx, api.Query{ProjectID: projectID})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("memory entry must be retained after prune, got %d", len(got))
	}
	if got[0].HasFreshCitation() {
		t.Error("citation should be stale after prune")
	}
}
