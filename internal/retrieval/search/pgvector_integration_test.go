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

// TestPgVectorANN_FullRecallUnderMultiProject is the filtered-ANN recall assertion.
// With more than one project sharing the global HNSW index, querying one project
// must return EXACTLY that project's chunks AND a full TopK when the project has at
// least TopK chunks — i.e. the project/snapshot filter must not silently shrink the
// result below TopK (which a naive post-filter over a global HNSW scan would do).
// This exercises the explicit c.project_id predicate plus strict-order iterative
// scan and is the correctness assertion that matters at the default ~few-thousand
// chunk scale.
func TestPgVectorANN_FullRecallUnderMultiProject(t *testing.T) {
	pool, ctx := connectDB(t)
	const perProject = 60
	const topK = 20

	alpha := make([]string, perProject)
	beta := make([]string, perProject)
	for i := 0; i < perProject; i++ {
		alpha[i] = fmt.Sprintf("alpha project chunk %d about subsystem %d", i, i%7)
		beta[i] = fmt.Sprintf("beta project chunk %d about subsystem %d", i, i%7)
	}
	pAlpha := seedSnapshot(t, ctx, pool, alpha)
	_ = seedSnapshot(t, ctx, pool, beta)

	store := search.NewPgVectorStore(pool)
	emb := embed.NewHashClient()
	// Query with a beta-flavoured vector against the ALPHA project: the filter must
	// still surface a full TopK of alpha chunks, never a beta chunk.
	qvec, _ := emb.EmbedQuery(ctx, "beta project chunk 0 about subsystem 0")
	hits, err := store.SearchByVector(ctx, search.VectorQuery{ProjectID: pAlpha, Vector: qvec, TopK: topK})
	if err != nil {
		t.Fatalf("SearchByVector: %v", err)
	}
	if len(hits) != topK {
		t.Fatalf("filtered ANN recall: got %d hits, want full TopK=%d (project has %d chunks)", len(hits), topK, perProject)
	}
	for _, h := range hits {
		if !strings.Contains(h.Content, "alpha project") {
			t.Errorf("recall leak: got %q, want only the queried (alpha) project's chunks", h.Content)
		}
	}
}

// TestBenchRetrieval_p95LatencyWithin1s is the authoritative AC-079 gate (NFR-003):
// it measures p95 ANN latency against the REAL pgvector/HNSW path (not a brute-force
// fake) and asserts the <=1s budget.
//
// Lane disposition:
//   - DEFAULT (CI integration lane): runs at 5000 chunks (overridable via
//     CODEATLAS_ANN_CORPUS env var). This validates the genuine HNSW+filter path
//     and the p95<=1s assertion at an achievable scale on every integration run.
//   - LOAD lane: set CODEATLAS_ANN_CORPUS=100000 in a perf/load environment to
//     exercise the full NFR-003 100k-scale baseline. The 100k figure is intentionally
//     NOT asserted in CI — CI proves correctness of the HNSW+filter path and p95 at
//     the smaller scale; the load lane proves the 100k baseline.
//
// Requires CODEATLAS_DB_DSN; skips cleanly without it so the unit suite stays green.
func TestBenchRetrieval_p95LatencyWithin1s(t *testing.T) {
	pool, ctx := connectDB(t)
	corpus := 5000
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
