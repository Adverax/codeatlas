package search

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgVectorStore is the ADR-0007 shared_db read model: it reads the chunk and
// embedding TABLES that CTX-002 owns (ingestion_chunks, ingestion_chunk_members,
// ingestion_snapshots) directly via SQL, satisfying VectorStore. It runs hybrid
// retrieval (pgvector HNSW ANN + PostgreSQL FTS/GIN keyword) in a single SQL
// round-trip (ADR-0013). It never imports CTX-002's Go packages (NFR-007) and
// never writes these tables.
type PgVectorStore struct {
	pool *pgxpool.Pool
}

// ftsConfig is the PostgreSQL text-search configuration used for BOTH the indexed
// tsvector column (migration 0007) and the query parse below. It MUST match the
// regconfig used in 0007_chunks_fts.up.sql so query lexemes line up with indexed
// lexemes.
const ftsConfig = "english"

// NewPgVectorStore builds the pgvector read model over the shared pool.
func NewPgVectorStore(pool *pgxpool.Pool) *PgVectorStore { return &PgVectorStore{pool: pool} }

// activeSnapshotCTE resolves the project's most recent snapshot (active), or the
// explicitly pinned snapshot when q.SnapshotID is set. ingestion_snapshots.job_id
// is 1:1 with a completed ingestion job, and "chunks in snapshot S" is the set of
// ingestion_chunk_members rows with that job_id (per 0005_chunks.up.sql).
//
// The explicit `c.project_id = $1` predicate is defense-in-depth: it is the tenant
// boundary (FR-019) independent of the snapshot/member join, and it lets the
// planner prune to the project's chunks before the ANN scan. Combined with
// strict-order iterative scan (see SearchByVector) it guarantees full-TopK recall
// even when the project is a small slice of a globally-indexed corpus.
const searchSQL = `
WITH active AS (
    SELECT s.id AS snapshot_id, s.job_id, s.commit_hash
    FROM ingestion_snapshots s
    WHERE s.project_id = $1
      AND ($2 = '' OR s.id = $2::uuid)
    ORDER BY s.created_at DESC
    LIMIT 1
)
SELECT c.id, c.file_path, c.start_line, c.end_line, c.symbol_name,
       c.language, c.chunk_type, c.content,
       a.snapshot_id::text, a.commit_hash,
       1 - (c.embedding <=> $3::vector) AS score
FROM active a
JOIN ingestion_chunk_members m ON m.job_id = a.job_id
JOIN ingestion_chunks c        ON c.id = m.chunk_id
WHERE c.project_id = $1
ORDER BY c.embedding <=> $3::vector
LIMIT $4`

// hybridSQL runs the ADR-0013 single-round-trip hybrid query. It evaluates the
// vector ANN branch (vec) and the FTS keyword branch (kw) INDEPENDENTLY against the
// active snapshot — each branch keeps its own ORDER BY ... LIMIT so the planner can
// use the HNSW index for vec and the GIN index for kw — then FULL OUTER JOINs them
// on chunk id and ranks by the weighted combination.
//
// Score normalisation (so the two signals are comparable, FR-011):
//   - vector_score = GREATEST(0, 1 − cosine_distance) ∈ [0,1]
//   - keyword_score = ts_rank_cd(tsv, query, 32) ∈ [0,1): flag 32 divides the rank
//     by (rank+1), bounding the otherwise-unbounded ts_rank into [0,1).
//
// final_score = $6·vector_score + (1−$6)·keyword_score, mirroring combineScores in
// search.go. websearch_to_tsquery safely parses arbitrary user text (no injection,
// no syntax errors) and yields an EMPTY query for all-stopword/empty input, in
// which case the kw branch returns nothing and the result degrades to vector-only.
//
// Params: $1 project_id, $2 snapshot_id ('' = active), $3 query vector,
// $4 topK, $5 query text, $6 vector weight α.
const hybridSQL = `
WITH active AS (
    SELECT s.id AS snapshot_id, s.job_id, s.commit_hash
    FROM ingestion_snapshots s
    WHERE s.project_id = $1
      AND ($2 = '' OR s.id = $2::uuid)
    ORDER BY s.created_at DESC
    LIMIT 1
),
vec AS (
    SELECT c.id, GREATEST(0, 1 - (c.embedding <=> $3::vector))::float8 AS vscore
    FROM active a
    JOIN ingestion_chunk_members m ON m.job_id = a.job_id
    JOIN ingestion_chunks c        ON c.id = m.chunk_id
    WHERE c.project_id = $1
    ORDER BY c.embedding <=> $3::vector
    LIMIT $4
),
kw AS (
    SELECT c.id, ts_rank_cd(c.content_tsv, q.query, 32)::float8 AS kscore
    FROM active a
    JOIN ingestion_chunk_members m ON m.job_id = a.job_id
    JOIN ingestion_chunks c        ON c.id = m.chunk_id
    CROSS JOIN websearch_to_tsquery('` + ftsConfig + `', $5) AS q(query)
    WHERE c.project_id = $1
      AND c.content_tsv @@ q.query
    ORDER BY kscore DESC
    LIMIT $4
),
combined AS (
    SELECT COALESCE(v.id, k.id) AS id,
           COALESCE(v.vscore, 0) AS vscore,
           COALESCE(k.kscore, 0) AS kscore
    FROM vec v
    FULL OUTER JOIN kw k ON k.id = v.id
)
SELECT c.id, c.file_path, c.start_line, c.end_line, c.symbol_name,
       c.language, c.chunk_type, c.content,
       a.snapshot_id::text, a.commit_hash,
       cb.vscore,
       cb.kscore,
       ($6::float8 * cb.vscore + (1 - $6::float8) * cb.kscore) AS score
FROM combined cb
JOIN ingestion_chunks c ON c.id = cb.id
CROSS JOIN active a
ORDER BY score DESC
LIMIT $4`

// SearchByVector runs hybrid retrieval (ADR-0013) when q.QueryText is set and the
// legacy vector-only HNSW ANN otherwise. pgvector's <=> is the cosine distance
// operator; ordering by it ascending yields nearest-first, and the HNSW index on
// (embedding vector_cosine_ops) serves the ORDER BY ... LIMIT in a single
// round-trip (ADR-0007, NFR-003). The hybrid path additionally runs a GIN/FTS
// keyword match and combines both signals in the SAME round-trip (see hybridSQL).
// Vector similarity is reported as 1 - distance.
//
// Filtered-ANN recall: the HNSW index is global (no project predicate), so a
// project that is a small slice of the corpus could otherwise return FEWER than
// TopK survivors after the project/snapshot filter. The search therefore runs in a
// transaction with `SET LOCAL hnsw.iterative_scan = strict_order` (pgvector >= 0.8)
// so the filtered scan keeps walking the graph until TopK survivors are found.
// pgvector >= 0.8 is RECOMMENDED for correct filtered-ANN recall; older versions
// lack the GUC and degrade to best-effort recall (the SET is tolerated, see below).
func (s *PgVectorStore) SearchByVector(ctx context.Context, q VectorQuery) ([]ChunkHit, error) {
	if q.ProjectID == "" {
		return nil, fmt.Errorf("pgvector: project id is required")
	}
	if len(q.Vector) == 0 {
		return nil, fmt.Errorf("pgvector: query vector is empty")
	}
	topK := q.TopK
	if topK <= 0 {
		topK = 20
	}
	lit := encodeVector(q.Vector)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("pgvector: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only; rollback on the success path is harmless

	enableIterativeScan(ctx, tx)

	// HYBRID path (ADR-0013): when keyword text is present, run vector ANN + FTS in
	// one round-trip and combine. Otherwise keep the legacy vector-only path so
	// direct vector callers (and pre-FTS deployments) are unaffected.
	if strings.TrimSpace(q.QueryText) != "" {
		return scanHits(ctx, tx, hybridSQL, true,
			q.ProjectID, q.SnapshotID, lit, topK, q.QueryText, q.VectorWeight)
	}
	return scanHits(ctx, tx, searchSQL, false,
		q.ProjectID, q.SnapshotID, lit, topK)
}

// scanHits runs sql and scans the result rows into ChunkHits. When hybrid is true
// the SELECT carries the extra vscore/kscore columns (the hybrid query); otherwise
// it is the vector-only SELECT whose score IS the vector similarity.
func scanHits(ctx context.Context, tx pgx.Tx, sql string, hybrid bool, args ...any) ([]ChunkHit, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("pgvector: query: %w", err)
	}
	defer rows.Close()

	var hits []ChunkHit
	for rows.Next() {
		var h ChunkHit
		if hybrid {
			if err := rows.Scan(
				&h.ChunkID, &h.FilePath, &h.StartLine, &h.EndLine, &h.SymbolName,
				&h.Language, &h.ChunkType, &h.Content, &h.SnapshotID, &h.CommitHash,
				&h.VectorScore, &h.KeywordScore, &h.Score,
			); err != nil {
				return nil, fmt.Errorf("pgvector: scan: %w", err)
			}
		} else {
			if err := rows.Scan(
				&h.ChunkID, &h.FilePath, &h.StartLine, &h.EndLine, &h.SymbolName,
				&h.Language, &h.ChunkType, &h.Content, &h.SnapshotID, &h.CommitHash, &h.Score,
			); err != nil {
				return nil, fmt.Errorf("pgvector: scan: %w", err)
			}
			h.VectorScore = h.Score // vector-only: the single signal is the vector score
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pgvector: rows: %w", err)
	}
	return hits, nil
}

// enableIterativeScan turns on pgvector's strict-order iterative scan for the ANN
// query so filtered searches keep scanning until TopK survivors are found. It is
// best-effort: the SET runs inside a SAVEPOINT (a pgx nested transaction) so that
// on older pgvector (< 0.8), which lacks the GUC, the resulting "unrecognized
// configuration parameter" error rolls back ONLY the subtransaction and leaves the
// outer search transaction usable rather than failing the search.
func enableIterativeScan(ctx context.Context, tx pgx.Tx) {
	sp, err := tx.Begin(ctx) // SAVEPOINT
	if err != nil {
		return
	}
	if _, err := sp.Exec(ctx, "SET LOCAL hnsw.iterative_scan = strict_order"); err != nil {
		_ = sp.Rollback(ctx) // older pgvector lacks the GUC: ignore and proceed
		return
	}
	_ = sp.Commit(ctx) // RELEASE SAVEPOINT — the SET LOCAL persists for the outer tx
}

// encodeVector renders a float32 slice as a pgvector literal "[v0,v1,...]". It
// mirrors the ingestion store's encoder so the query vector and stored embeddings
// share an identical wire format.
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
