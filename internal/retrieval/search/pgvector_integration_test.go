//go:build integration

package search_test

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/adverax/codeatlas/internal/platform/migrate"
	"github.com/adverax/codeatlas/internal/retrieval/embed"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// connectDB connects to the shared schema and applies migrations. It skips when
// CODEATLAS_DB_DSN is unset so the unit suite stays infra-free.
func connectDB(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("CODEATLAS_DB_DSN")
	if dsn == "" {
		t.Skip("CODEATLAS_DB_DSN not set; skipping pgvector integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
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

func encodeVector(vec []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, v := range vec {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(v), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// seedSnapshot inserts a project + completed-job snapshot with the given chunk
// contents (each embedded with the retrieval hash client so the column width
// matches vector(1536)). It returns the project id and the snapshot's commit. It
// writes via raw SQL against the shared CTX-002 schema, demonstrating the ADR-0007
// shared_db read model from the CTX-003 side (no CTX-002 Go import).
func seedSnapshot(t *testing.T, ctx context.Context, pool *pgxpool.Pool, contents []string) (projectID string) {
	t.Helper()
	projectID = uuid.NewString()
	jobID := uuid.NewString()
	snapshotID := uuid.NewString()
	emb := embed.NewHashClient()

	_, err := pool.Exec(ctx, `
INSERT INTO ingestion_jobs (id, project_id, trigger_event_id, trigger_reason, status, snapshot_id)
VALUES ($1, $2, $3, 'reindex_triggered', 'completed', $4)`,
		jobID, projectID, uuid.NewString(), snapshotID)
	if err != nil {
		t.Fatalf("insert job: %v", err)
	}
	_, err = pool.Exec(ctx, `
INSERT INTO ingestion_snapshots (id, project_id, job_id, commit_hash)
VALUES ($1, $2, $3, 'commit-xyz')`, snapshotID, projectID, jobID)
	if err != nil {
		t.Fatalf("insert snapshot: %v", err)
	}
	for i, content := range contents {
		vec, _ := emb.EmbedQuery(ctx, content)
		chunkID := uuid.NewString()
		_, err := pool.Exec(ctx, `
INSERT INTO ingestion_chunks
    (id, project_id, content_hash, file_path, start_line, end_line, chunk_type,
     symbol_name, language, content, heading_path, embedding)
VALUES ($1, $2, $3, $4, $5, $6, 'text', $7, 'go', $8, '', $9::vector)`,
			chunkID, projectID, fmt.Sprintf("h-%s-%d", projectID, i),
			fmt.Sprintf("file_%d.go", i), 1, 10, fmt.Sprintf("Sym%d", i),
			content, encodeVector(vec))
		if err != nil {
			t.Fatalf("insert chunk %d: %v", i, err)
		}
		if _, err := pool.Exec(ctx, `
INSERT INTO ingestion_chunk_members (job_id, chunk_id) VALUES ($1, $2)`, jobID, chunkID); err != nil {
			t.Fatalf("insert member %d: %v", i, err)
		}
	}
	return projectID
}

// TestPgVectorANN_RanksNearestFirst verifies the HNSW cosine ANN query returns the
// chunk most similar to the query vector first, scoped to the project's active
// snapshot (ADR-0007, ADR-0013).
func TestPgVectorANN_RanksNearestFirst(t *testing.T) {
	pool, ctx := connectDB(t)
	contents := []string{
		"the payments module handles billing and invoices",
		"the authentication layer validates JWT tokens",
		"the search engine runs pgvector ANN queries",
	}
	projectID := seedSnapshot(t, ctx, pool, contents)

	store := search.NewPgVectorStore(pool)
	emb := embed.NewHashClient()
	// Query with the exact text of contents[2]; the hash embedder is deterministic
	// so its own chunk must be the nearest neighbour (cosine ~1).
	qvec, _ := emb.EmbedQuery(ctx, contents[2])

	hits, err := store.SearchByVector(ctx, search.VectorQuery{
		ProjectID: projectID, Vector: qvec, TopK: 3,
	})
	if err != nil {
		t.Fatalf("SearchByVector: %v", err)
	}
	if len(hits) != 3 {
		t.Fatalf("got %d hits, want 3", len(hits))
	}
	if hits[0].Content != contents[2] {
		t.Errorf("nearest hit = %q, want %q", hits[0].Content, contents[2])
	}
	if hits[0].Score < 0.99 {
		t.Errorf("self-match score = %f, want ~1.0", hits[0].Score)
	}
	// Citation metadata must be populated from the shared schema.
	if hits[0].FilePath == "" || hits[0].SnapshotID == "" || hits[0].CommitHash != "commit-xyz" {
		t.Errorf("citation metadata incomplete: %+v", hits[0])
	}
}

// TestPgVectorANN_ScopedToProject verifies the search never returns another
// project's chunks (FR-019 + ADR-0007 project filtering).
func TestPgVectorANN_ScopedToProject(t *testing.T) {
	pool, ctx := connectDB(t)
	p1 := seedSnapshot(t, ctx, pool, []string{"project one alpha chunk"})
	_ = seedSnapshot(t, ctx, pool, []string{"project two beta chunk"})

	store := search.NewPgVectorStore(pool)
	emb := embed.NewHashClient()
	qvec, _ := emb.EmbedQuery(ctx, "project two beta chunk")
	hits, err := store.SearchByVector(ctx, search.VectorQuery{ProjectID: p1, Vector: qvec, TopK: 10})
	if err != nil {
		t.Fatalf("SearchByVector: %v", err)
	}
	for _, h := range hits {
		if strings.Contains(h.Content, "project two") {
			t.Errorf("project scope leaked: got %q for project %s", h.Content, p1)
		}
	}
}

// TestBenchRetrieval_p95LatencyWithin1s_Integration measures p95 ANN latency over a
// seeded corpus against real pgvector/HNSW and asserts the NFR-003 ≤1s budget
// (AC-079). Corpus size is bounded by CODEATLAS_ANN_CORPUS (default 2000) so CI
// stays fast; point it at 100000 for the full-scale baseline.
func TestBenchRetrieval_p95LatencyWithin1s_Integration(t *testing.T) {
	pool, ctx := connectDB(t)
	corpus := 2000
	if v := os.Getenv("CODEATLAS_ANN_CORPUS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			corpus = n
		}
	}
	contents := make([]string, corpus)
	for i := range contents {
		contents[i] = fmt.Sprintf("chunk number %d about subsystem %d", i, i%37)
	}
	projectID := seedSnapshot(t, ctx, pool, contents)

	store := search.NewPgVectorStore(pool)
	emb := embed.NewHashClient()
	const trials = 50
	lat := make([]time.Duration, trials)
	for i := 0; i < trials; i++ {
		qvec, _ := emb.EmbedQuery(ctx, fmt.Sprintf("chunk number %d about subsystem %d", i*13%corpus, i%37))
		start := time.Now()
		if _, err := store.SearchByVector(ctx, search.VectorQuery{ProjectID: projectID, Vector: qvec, TopK: 20}); err != nil {
			t.Fatalf("trial %d: %v", i, err)
		}
		lat[i] = time.Since(start)
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	idx := (len(lat)*95 + 99) / 100
	if idx > len(lat) {
		idx = len(lat)
	}
	p95 := lat[idx-1]
	if p95 > time.Second {
		t.Fatalf("p95 ANN latency %s exceeds 1s budget over %d chunks (NFR-003)", p95, corpus)
	}
	t.Logf("p95 ANN latency over %d chunks: %s", corpus, p95)
}
