package search

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgVectorStore is the ADR-0007 shared_db read model: it reads the chunk and
// embedding TABLES that CTX-002 owns (ingestion_chunks, ingestion_chunk_members,
// ingestion_snapshots) directly via SQL, satisfying VectorStore. It runs hybrid
// retrieval (pgvector HNSW ANN + PostgreSQL FTS/GIN keyword) in a single SQL
// round-trip (ADR-0013). It never imports CTX-002's Go packages (NFR-007) and
// never writes these tables.
//
// FTS capability: the hybrid path references c.content_tsv (migration 0007). If
// that column is absent (e.g. the binary deployed before the migration ran) the
// store degrades to the vector-only path with a one-time WARNING rather than
// hard-failing every query with SQLSTATE 42703. The capability is probed once and
// cached (see hasFTS).
type PgVectorStore struct {
	pool   *pgxpool.Pool
	logger *slog.Logger

	// ftsProbe checks whether the FTS column (content_tsv) exists. It is a field so
	// tests can inject a deterministic result without Postgres; nil means use the
	// real information_schema lookup over the pool.
	ftsProbe func(context.Context) (bool, error)

	// now returns the current time; a field so the probe backoff is testable
	// without sleeping. nil means use time.Now.
	now func() time.Time

	ftsMu        sync.Mutex
	ftsChecked   bool      // true once a successful probe has cached a result
	ftsPresent   bool      // cached probe result
	ftsFailUntil time.Time // negative cache: suppress re-probe + re-warn until this instant after a probe error
}

// ftsProbeBackoff bounds how often a FAILING capability probe re-runs. A probe
// error (e.g. DB down) is transient, so it is not cached permanently — but it is
// negative-cached for this window so an outage does not re-probe and re-emit the
// WARNING on every query. After the window elapses the next query re-probes.
const ftsProbeBackoff = 30 * time.Second

// ftsConfig is the PostgreSQL text-search configuration used for BOTH the indexed
// tsvector column (migration 0007) and the query parse below. It MUST match the
// regconfig used in 0007_chunks_fts.up.sql so query lexemes line up with indexed
// lexemes.
const ftsConfig = "english"

// PgVectorOption customises a PgVectorStore. Options keep the constructor
// backward-compatible (existing callers pass none).
type PgVectorOption func(*PgVectorStore)

// WithLogger sets the logger used for the one-time FTS-capability warning. When
// unset the store uses slog.Default().
func WithLogger(l *slog.Logger) PgVectorOption {
	return func(s *PgVectorStore) {
		if l != nil {
			s.logger = l
		}
	}
}

// NewPgVectorStore builds the pgvector read model over the shared pool.
func NewPgVectorStore(pool *pgxpool.Pool, opts ...PgVectorOption) *PgVectorStore {
	s := &PgVectorStore{pool: pool, logger: slog.Default()}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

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

// hybridSQL runs the ADR-0013 single-round-trip hybrid query using Reciprocal Rank
// Fusion (RRF). It evaluates the vector ANN branch (vec) and the FTS keyword branch
// (kw) INDEPENDENTLY against the active snapshot — each branch keeps its own
// ORDER BY ... LIMIT so the planner can use the HNSW index for vec and the GIN index
// for kw — then FULL OUTER JOINs them on chunk id and ranks by the fused score.
//
// CRITICAL (NFR-003): each branch's index-accelerated top-N runs in an INNER
// subquery whose ORDER BY ... LIMIT is exactly what the index serves (vec: the HNSW
// distance order; kw: the GIN @@ match feeding a bounded ts_rank sort). The
// ROW_NUMBER() that assigns the per-side rank is applied at the OUTER level OVER ()
// the already-limited rows, preserving the inner order — so the window is NOT
// evaluated over every project chunk (which would force a total ordering the HNSW
// index cannot accelerate and fall back to an exact scan at 100k).
//
// Why RRF instead of a raw-score linear blend (FR-011, AC-031/AC-032): cosine
// similarity (~0.5–0.95) and ts_rank_cd (~0.05–0.3) live on incompatible
// distributions, so α·cosine + (1−α)·ts_rank buries keyword-only identifier matches
// regardless of α. RRF is RANK-based, hence immune to that scale mismatch:
//   - each side RANKs its candidates (ROW_NUMBER): vector_rank by ascending cosine
//     distance, keyword_rank by descending ts_rank_cd.
//   - both sides OVER-FETCH ($8 = K·multiplier candidates) so a chunk just outside
//     TopK on one signal but strong combined still competes.
//   - rrf_score = $6/($7 + vector_rank) + (1−$6)/($7 + keyword_rank), where $7 is the
//     standard RRF constant (default 60) and the side weights are derived from the
//     existing α (w_vec = α, w_kw = 1−α; the identifier-query boost raises w_kw). A
//     side that did not rank the chunk (NULL rank after the FULL OUTER JOIN)
//     contributes 0.
//
// websearch_to_tsquery safely parses arbitrary user text (no injection, no syntax
// errors) and yields an EMPTY query for all-stopword/empty input, in which case the
// kw branch returns nothing and the result degrades to vector-only.
//
// Params: $1 project_id, $2 snapshot_id ('' = active), $3 query vector,
// $4 topK (final), $5 query text, $6 vector weight α, $7 rrf_k constant,
// $8 per-side candidate limit (K·multiplier).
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
    -- Inner query does the HNSW top-N: a pure "ORDER BY distance LIMIT $8" is
    -- exactly what the HNSW index serves -- no secondary sort key here (a tie-break
    -- column would force a full sort and defeat the index; cosine distance over
    -- float vectors is effectively unique, so a tie-break buys nothing). ROW_NUMBER()
    -- OVER () then ranks the already-limited rows in the outer level, preserving
    -- the inner distance order.
    SELECT s.id, ROW_NUMBER() OVER () AS vector_rank
    FROM (
        SELECT c.id
        FROM active a
        JOIN ingestion_chunk_members m ON m.job_id = a.job_id
        JOIN ingestion_chunks c        ON c.id = m.chunk_id
        WHERE c.project_id = $1
        ORDER BY c.embedding <=> $3::vector
        LIMIT $8
    ) s
),
kw AS (
    -- Symmetric structure: inner GIN @@ match feeds a bounded ts_rank sort
    -- (stable id tie-break) LIMIT $8; ROW_NUMBER() OVER () ranks the limited rows.
    SELECT s.id, ROW_NUMBER() OVER () AS keyword_rank
    FROM (
        SELECT c.id
        FROM active a
        JOIN ingestion_chunk_members m ON m.job_id = a.job_id
        JOIN ingestion_chunks c        ON c.id = m.chunk_id
        CROSS JOIN websearch_to_tsquery('` + ftsConfig + `', $5) AS q(query)
        WHERE c.project_id = $1
          AND c.content_tsv @@ q.query
        ORDER BY ts_rank_cd(c.content_tsv, q.query, 32) DESC, c.id
        LIMIT $8
    ) s
),
combined AS (
    SELECT COALESCE(v.id, k.id) AS id,
           v.vector_rank,
           k.keyword_rank
    FROM vec v
    FULL OUTER JOIN kw k ON k.id = v.id
),
scored AS (
    SELECT cb.id,
           CASE WHEN cb.vector_rank IS NULL THEN 0::float8
                ELSE $6::float8 / ($7::float8 + cb.vector_rank) END AS vscore,
           CASE WHEN cb.keyword_rank IS NULL THEN 0::float8
                ELSE (1 - $6::float8) / ($7::float8 + cb.keyword_rank) END AS kscore
    FROM combined cb
)
SELECT c.id, c.file_path, c.start_line, c.end_line, c.symbol_name,
       c.language, c.chunk_type, c.content,
       a.snapshot_id::text, a.commit_hash,
       sc.vscore,
       sc.kscore,
       (sc.vscore + sc.kscore) AS score
FROM scored sc
JOIN ingestion_chunks c ON c.id = sc.id
CROSS JOIN active a
ORDER BY score DESC, c.id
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

	// Decide hybrid vs vector-only BEFORE opening the tx. Hybrid requires BOTH a
	// keyword query AND the FTS column (migration 0007). When the column is absent we
	// fall back to vector-only (with a one-time warning) so a migrate-after-deploy
	// ordering degrades gracefully instead of erroring with SQLSTATE 42703 on every
	// query. The probe runs on the pool (outside the search tx) and is cached.
	hybrid := chooseHybrid(q.QueryText, s.hasFTS(ctx))

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("pgvector: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only; rollback on the success path is harmless

	enableIterativeScan(ctx, tx)

	// HYBRID path (ADR-0013): run vector ANN + FTS in one round-trip and fuse with
	// Reciprocal Rank Fusion. Otherwise keep the legacy vector-only path so direct
	// vector callers (and pre-FTS deployments) are unaffected.
	if hybrid {
		rrfK, candidates := rrfParams(q, topK)
		return scanHits(ctx, tx, hybridSQL, true,
			q.ProjectID, q.SnapshotID, lit, topK, q.QueryText, q.VectorWeight, rrfK, candidates)
	}
	return scanHits(ctx, tx, searchSQL, false,
		q.ProjectID, q.SnapshotID, lit, topK)
}

// chooseHybrid reports whether the hybrid (vector + keyword) path can run: it needs
// a non-empty keyword query AND the FTS column present. With the column absent the
// caller falls back to vector-only, so the query never references content_tsv and
// cannot raise the undefined-column error.
func chooseHybrid(queryText string, ftsPresent bool) bool {
	return strings.TrimSpace(queryText) != "" && ftsPresent
}

// rrfParams resolves the Reciprocal Rank Fusion constant and the per-side candidate
// over-fetch limit for q, applying the package defaults when q leaves them unset.
func rrfParams(q VectorQuery, topK int) (rrfK, candidates int) {
	rrfK = q.RRFK
	if rrfK <= 0 {
		rrfK = defaultRRFK
	}
	mult := q.CandidateMultiplier
	if mult <= 0 {
		mult = defaultCandidateMultiplier
	}
	candidates = topK * mult
	if candidates < topK {
		candidates = topK
	}
	return rrfK, candidates
}

// hasFTS reports whether the FTS column content_tsv (migration 0007) exists. The
// result of a SUCCESSFUL probe is cached for the store's lifetime; a probe error is
// not cached (transient connectivity is retried on the next call) and is treated as
// "absent" for the current query. The first time the column is found absent it logs
// a single clear WARNING pointing at migration 0007.
func (s *PgVectorStore) hasFTS(ctx context.Context) bool {
	s.ftsMu.Lock()
	defer s.ftsMu.Unlock()
	if s.ftsChecked {
		return s.ftsPresent
	}

	// Negative cache: a recent probe failed; don't re-probe or re-warn until the
	// backoff elapses so a DB outage does not spam logs on every query.
	now := s.nowFn()
	if !s.ftsFailUntil.IsZero() && now.Before(s.ftsFailUntil) {
		return false
	}

	probe := s.ftsProbe
	if probe == nil {
		probe = s.realFTSProbe
	}
	present, err := probe(ctx)
	if err != nil {
		// Transient error: not cached permanently. Negative-cache for the backoff
		// window (suppressing re-probe + re-warn) then re-probe. Degrade this query
		// to vector-only.
		s.ftsFailUntil = now.Add(ftsProbeBackoff)
		s.logger.Warn("pgvector: FTS capability probe failed; using vector-only for this query",
			slog.Any("error", err))
		return false
	}

	s.ftsChecked = true
	s.ftsPresent = present
	if !present {
		s.logger.Warn("FTS column content_tsv missing; run migration 0007 — degrading to vector-only search")
	}
	return present
}

// nowFn returns the store's clock, defaulting to time.Now when unset.
func (s *PgVectorStore) nowFn() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// realFTSProbe looks up content_tsv in information_schema. It is the production
// PgVectorStore.ftsProbe.
func (s *PgVectorStore) realFTSProbe(ctx context.Context) (bool, error) {
	const probeSQL = `SELECT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_name = 'ingestion_chunks' AND column_name = 'content_tsv'
    )`
	var present bool
	if err := s.pool.QueryRow(ctx, probeSQL).Scan(&present); err != nil {
		return false, fmt.Errorf("pgvector: probe content_tsv: %w", err)
	}
	return present, nil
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
