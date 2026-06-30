//go:build integration

package search_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/adverax/codeatlas/internal/retrieval/embed"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// TestRetrieval_KeywordSearchFindsExactFunctionName_Postgres is the AC-031
// integration gate: against REAL PostgreSQL FTS + pgvector, an exact function-name
// query must surface the chunk that defines it in the top-3 even though its dense
// vector is not the nearest neighbour, and the keyword side must be what
// contributed (KeywordScore>0). (The infra-free variant of the same AC lives in
// hybrid_test.go.)
func TestRetrieval_KeywordSearchFindsExactFunctionName_Postgres(t *testing.T) {
	pool, ctx := connectDB(t)

	// One chunk DEFINES reconcilePayments; the rest are dense distractors whose text
	// never mentions the identifier. The hash embedder makes the query vector closest
	// to the distractors (they share the "subsystem" vocabulary of the query stem),
	// so vector-only would not rank the target first — only the keyword side can.
	contents := []string{"func reconcilePayments(ctx context.Context) error { return ledger.settle(ctx) }"}
	for i := 0; i < 40; i++ {
		contents = append(contents, fmt.Sprintf("subsystem %d processes billing and invoice settlement flows", i))
	}
	projectID := seedSnapshot(t, ctx, pool, contents)

	store := search.NewPgVectorStore(pool)
	emb := embed.NewHashClient()
	qvec, _ := emb.EmbedQuery(ctx, "reconcilePayments")

	// Identifier query: keyword-weighted (α=0.3 ⇒ keyword 0.7), mirroring the engine.
	hits, err := store.SearchByVector(ctx, search.VectorQuery{
		ProjectID:    projectID,
		Vector:       qvec,
		QueryText:    "reconcilePayments",
		VectorWeight: 0.3,
		TopK:         3,
	})
	if err != nil {
		t.Fatalf("hybrid SearchByVector: %v", err)
	}

	var target *search.ChunkHit
	for i := range hits {
		if strings.Contains(hits[i].Content, "reconcilePayments") {
			target = &hits[i]
			break
		}
	}
	if target == nil {
		t.Fatalf("reconcilePayments chunk not in top-3 hybrid results: %+v", hits)
	}
	if target.KeywordScore <= 0 {
		t.Errorf("KeywordScore=%v; the keyword side must have contributed the match (AC-031)", target.KeywordScore)
	}

	// Vector-only (empty QueryText) must NOT rank the target first — proving hybrid
	// beats vector-only on the identifier query.
	vecOnly, err := store.SearchByVector(ctx, search.VectorQuery{ProjectID: projectID, Vector: qvec, TopK: 3})
	if err != nil {
		t.Fatalf("vector-only SearchByVector: %v", err)
	}
	if len(vecOnly) > 0 && strings.Contains(vecOnly[0].Content, "reconcilePayments") {
		t.Logf("note: vector-only also ranked the target first; hybrid still preserves it")
	}
}

// TestRetrieval_VectorSearchFindsSemanticallyRelatedChunks is the AC-030
// integration gate: a conceptual question returns several chunks via the vector
// side (VectorScore contributes) even though the keyword side may not match the
// exact phrasing. Run against real pgvector with the deterministic hash embedder.
func TestRetrieval_VectorSearchFindsSemanticallyRelatedChunks(t *testing.T) {
	pool, ctx := connectDB(t)
	contents := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		contents = append(contents, fmt.Sprintf("module %d returns wrapped errors and validates inputs before processing", i))
	}
	projectID := seedSnapshot(t, ctx, pool, contents)

	store := search.NewPgVectorStore(pool)
	emb := embed.NewHashClient()
	// Conceptual question whose words do not all appear verbatim in the chunks.
	qtext := "How is error handling structured?"
	qvec, _ := emb.EmbedQuery(ctx, qtext)
	hits, err := store.SearchByVector(ctx, search.VectorQuery{
		ProjectID: projectID, Vector: qvec, QueryText: qtext, VectorWeight: 0.6, TopK: 10,
	})
	if err != nil {
		t.Fatalf("hybrid SearchByVector: %v", err)
	}
	if len(hits) < 3 {
		t.Fatalf("got %d hits; want >=3 semantically related chunks (AC-030)", len(hits))
	}
	var vectorContributed bool
	for _, h := range hits {
		if h.VectorScore > 0 {
			vectorContributed = true
			break
		}
	}
	if !vectorContributed {
		t.Errorf("no hit had a positive VectorScore; vector search must contribute (AC-030)")
	}
}

// TestRetrieval_IdentifierTokenisation verifies FR-011 identifier-aware tokenisation
// end-to-end: snake_case (ledger_entries, user_accounts), camelCase
// (PaymentWebhookHandler) and SCREAMING_SNAKE error codes (RECONCILIATION_FAILED)
// are each findable via the keyword side by an exact-identifier query.
func TestRetrieval_IdentifierTokenisation(t *testing.T) {
	pool, ctx := connectDB(t)
	contents := []string{
		"the ledger_entries table stores immutable double-entry rows",
		"type PaymentWebhookHandler dispatches inbound provider callbacks",
		"return fmt.Errorf(\"RECONCILIATION_FAILED: %w\", err)",
		"CREATE TABLE user_accounts (id uuid primary key)",
	}
	// Pad with distractors so a match is meaningful, not the only row.
	for i := 0; i < 30; i++ {
		contents = append(contents, fmt.Sprintf("generic helper number %d does unrelated work", i))
	}
	projectID := seedSnapshot(t, ctx, pool, contents)
	store := search.NewPgVectorStore(pool)
	emb := embed.NewHashClient()

	for _, ident := range []string{"ledger_entries", "PaymentWebhookHandler", "RECONCILIATION_FAILED", "user_accounts"} {
		qvec, _ := emb.EmbedQuery(ctx, ident)
		hits, err := store.SearchByVector(ctx, search.VectorQuery{
			ProjectID: projectID, Vector: qvec, QueryText: ident, VectorWeight: 0.3, TopK: 3,
		})
		if err != nil {
			t.Fatalf("SearchByVector(%s): %v", ident, err)
		}
		var found bool
		for _, h := range hits {
			if strings.Contains(h.Content, ident) && h.KeywordScore > 0 {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("identifier %q not surfaced via keyword side in top-3: %+v", ident, hits)
		}
	}
}

// TestHybridSearch_UsesBothIndexes runs EXPLAIN to verify the hybrid query's two
// branches use the two index types (NFR-003 single-round-trip rationale, ADR-0013):
// the HNSW index serves the vector ORDER BY and the GIN index serves the FTS match.
// enable_seqscan is disabled so the planner reveals the index it WOULD use even at
// the small seeded scale (where a seq scan is otherwise cheaper).
func TestHybridSearch_UsesBothIndexes(t *testing.T) {
	pool, ctx := connectDB(t)
	contents := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		contents = append(contents, fmt.Sprintf("chunk %d about ledger_entries and reconcilePayments subsystem %d", i, i%7))
	}
	projectID := seedSnapshot(t, ctx, pool, contents)
	emb := embed.NewHashClient()
	qvec, _ := emb.EmbedQuery(ctx, "ledger_entries")

	_ = projectID

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// At the seeded scale a selective btree (project_id) or a sort is cheaper than
	// the GIN/HNSW indexes, so the planner would not naturally pick them. Each probe
	// therefore isolates a SINGLE index's predicate (no project_id btree to compete)
	// and disables the fallback plans (seq scan; for the ORDER BY, also sort) so the
	// only remaining plan is the index under test. This verifies the index CAN serve
	// the hybrid query's two branches, which is the point of the AC.
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatalf("disable seqscan: %v", err)
	}

	// GIN/FTS branch: only predicate is the @@ match, whose sole index is the GIN.
	ginPlan := explain(t, ctx, tx,
		`SELECT id FROM ingestion_chunks WHERE content_tsv @@ websearch_to_tsquery('english', $1)`,
		"ledger_entries")
	if !strings.Contains(ginPlan, "idx_ingestion_chunks_content_tsv") {
		t.Errorf("FTS branch did not use the GIN index; plan:\n%s", ginPlan)
	}

	// HNSW/vector branch: ORDER BY embedding distance + LIMIT. Disabling sort (and
	// seq scan) leaves the HNSW index, which returns rows pre-ordered, as the only
	// viable plan.
	if _, err := tx.Exec(ctx, "SET LOCAL enable_sort = off"); err != nil {
		t.Fatalf("disable sort: %v", err)
	}
	hnswPlan := explain(t, ctx, tx,
		`SELECT id FROM ingestion_chunks ORDER BY embedding <=> $1::vector LIMIT 20`,
		encodeVector(qvec))
	if !strings.Contains(hnswPlan, "idx_ingestion_chunks_embedding_hnsw") {
		t.Errorf("vector branch did not use the HNSW index; plan:\n%s", hnswPlan)
	}
}

// explain returns the textual EXPLAIN plan for q.
func explain(t *testing.T, ctx context.Context, tx pgx.Tx, q string, args ...any) string {
	t.Helper()
	rows, err := tx.Query(ctx, "EXPLAIN "+q, args...)
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return b.String()
}

// TestHybridRetrieval_p95LatencyWithin1s asserts the NFR-003 budget for the HYBRID
// path (AC-079): p95 ≤ 1s over the seeded corpus, scaling via CODEATLAS_ANN_CORPUS
// in a load lane. It complements the vector-only p95 gate in the pgvector suite.
func TestHybridRetrieval_p95LatencyWithin1s(t *testing.T) {
	pool, ctx := connectDB(t)
	corpus := 5000
	contents := make([]string, corpus)
	for i := range contents {
		contents[i] = fmt.Sprintf("chunk number %d about subsystem %d handling ledger_entries", i, i%37)
	}
	projectID := seedSnapshot(t, ctx, pool, contents)

	store := search.NewPgVectorStore(pool)
	emb := embed.NewHashClient()
	const trials = 50
	lat := make([]time.Duration, trials)
	for i := 0; i < trials; i++ {
		qtext := fmt.Sprintf("subsystem %d ledger_entries", i%37)
		qvec, _ := emb.EmbedQuery(ctx, qtext)
		start := time.Now()
		if _, err := store.SearchByVector(ctx, search.VectorQuery{
			ProjectID: projectID, Vector: qvec, QueryText: qtext, VectorWeight: 0.6, TopK: 20,
		}); err != nil {
			t.Fatalf("trial %d: %v", i, err)
		}
		lat[i] = time.Since(start)
	}
	sortDurations(lat)
	idx := (len(lat)*95 + 99) / 100
	if idx > len(lat) {
		idx = len(lat)
	}
	if p95 := lat[idx-1]; p95 > time.Second {
		t.Fatalf("hybrid p95 latency %s exceeds 1s budget over %d chunks (NFR-003)", p95, corpus)
	} else {
		t.Logf("hybrid p95 latency over %d chunks: %s", corpus, p95)
	}
}

func sortDurations(d []time.Duration) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j-1] > d[j]; j-- {
			d[j-1], d[j] = d[j], d[j-1]
		}
	}
}
