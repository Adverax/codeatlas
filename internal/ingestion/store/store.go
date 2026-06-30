// Package store implements the Chunk & Snapshot Repository (COMP-014) of the
// CTX-002 Ingestion bounded context: it persists Chunks and their pgvector
// embeddings to PostgreSQL (ADR-0013) and serves the ADR-0005 reuse lookup.
//
// Chunks are content-addressed within a project: a UNIQUE (project_id,
// content_hash) constraint enforces INV-007 (no two chunks in a snapshot share a
// content_hash) and makes inserts idempotent — re-indexing the same commit
// inserts zero new chunk rows (NFR-006). The embedding is an inline NOT NULL
// vector column, so every persisted chunk has exactly one embedding (INV-006). A
// chunk's membership of a job (and therefore the snapshot a completed job
// references) is recorded in ingestion_chunk_members keyed by job_id, so reusing a
// chunk across snapshots links the existing row rather than copying it.
package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	ingevents "github.com/adverax/codeatlas/internal/ingestion/events"
	"github.com/adverax/codeatlas/internal/ingestion/job"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// Store is the pgx-backed chunk repository over the shared pool.
type Store struct {
	pool *pgxpool.Pool
}

// New builds the chunk store over the shared connection pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Store satisfies the orchestrator's incremental-reindex + retention surface
// (FR-014, CMD-014). All of its reads/writes stay within CTX-002's own tables.
var _ job.ReindexStore = (*Store)(nil)

// FindEmbedding returns a previously stored embedding for (project_id,
// content_hash), the ADR-0005 reuse lookup. A miss returns found=false, nil error.
// It satisfies the embed.Lookup port.
func (s *Store) FindEmbedding(ctx context.Context, projectID, contentHash string) ([]float32, bool, error) {
	var raw string
	err := s.pool.QueryRow(ctx,
		`SELECT embedding::text FROM ingestion_chunks WHERE project_id = $1 AND content_hash = $2`,
		projectID, contentHash).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: find embedding: %w", err)
	}
	vec, derr := decodeVector(raw)
	if derr != nil {
		return nil, false, fmt.Errorf("store: decode embedding: %w", derr)
	}
	return vec, true, nil
}

// SaveChunk persists one embedded chunk and links it to jobID. The chunk row is
// upserted on (project_id, content_hash): a fresh hash inserts a new row, a
// repeated hash (reuse / reindex) returns the existing row's id without changing
// it. Membership is inserted idempotently. created reports whether a NEW chunk row
// was inserted (false on reuse), so callers can distinguish persisted-new from
// reused without a second query.
//
// The chunk MUST carry exactly one embedding (INV-006); an unembedded chunk is
// rejected.
func (s *Store) SaveChunk(ctx context.Context, jobID string, c chunk.Chunk) (created bool, err error) {
	if !c.HasEmbedding() {
		return false, fmt.Errorf("store: refusing to persist chunk without an embedding (INV-006)")
	}
	vecLit := encodeVector(c.Embedding())

	err = s.withinTx(ctx, func(tx pgx.Tx) error {
		var (
			id        string
			wasInsert bool
		)
		// xmax = 0 on the returned row iff this statement INSERTed it (Postgres
		// idiom): a no-op DO UPDATE on conflict still RETURNs the row so we always
		// get its id, and xmax distinguishes insert from reuse.
		err := tx.QueryRow(ctx, `
INSERT INTO ingestion_chunks
    (id, project_id, content_hash, file_path, start_line, end_line,
     chunk_type, symbol_name, language, content, heading_path, embedding)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::vector)
ON CONFLICT (project_id, content_hash)
    DO UPDATE SET content_hash = EXCLUDED.content_hash
RETURNING id, (xmax = 0) AS inserted`,
			uuid.NewString(), c.ProjectID(), c.ContentHash(), c.FilePath(),
			c.StartLine(), c.EndLine(), string(c.Type()), c.SymbolName(),
			c.Language(), c.Content(), c.HeadingPathString(), vecLit,
		).Scan(&id, &wasInsert)
		if err != nil {
			return fmt.Errorf("store: upsert chunk: %w", err)
		}
		created = wasInsert

		_, err = tx.Exec(ctx, `
INSERT INTO ingestion_chunk_members (job_id, chunk_id)
VALUES ($1, $2)
ON CONFLICT (job_id, chunk_id) DO NOTHING`, jobID, id)
		if err != nil {
			return fmt.Errorf("store: link chunk member: %w", err)
		}
		return nil
	})
	return created, err
}

// SaveChunks persists ALL of a file's embedded chunks and links them to jobID in a
// single transaction so a mid-file store error rolls back the entire file — no
// orphan members are committed (no partial snapshot state). Re-running the same file
// is idempotent: repeated content_hashes hit the ON CONFLICT path and return
// created=false (reuse). All chunks MUST carry exactly one embedding (INV-006); an
// unembedded chunk is rejected before the transaction is opened.
//
// created is the count of brand-new chunk rows (never seen before in this project);
// reused is the count of rows that already existed (content-addressed reuse,
// NFR-006). The two always sum to len(chunks).
func (s *Store) SaveChunks(ctx context.Context, jobID string, chunks []chunk.Chunk) (created, reused int, err error) {
	// Pre-validate all chunks before opening the transaction (fail-fast INV-006).
	for i, c := range chunks {
		if !c.HasEmbedding() {
			return 0, 0, fmt.Errorf("store: refusing to persist chunk %d without an embedding (INV-006)", i)
		}
	}
	err = s.withinTx(ctx, func(tx pgx.Tx) error {
		for _, c := range chunks {
			vecLit := encodeVector(c.Embedding())
			var (
				id        string
				wasInsert bool
			)
			if qerr := tx.QueryRow(ctx, `
INSERT INTO ingestion_chunks
    (id, project_id, content_hash, file_path, start_line, end_line,
     chunk_type, symbol_name, language, content, heading_path, embedding)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::vector)
ON CONFLICT (project_id, content_hash)
    DO UPDATE SET content_hash = EXCLUDED.content_hash
RETURNING id, (xmax = 0) AS inserted`,
				uuid.NewString(), c.ProjectID(), c.ContentHash(), c.FilePath(),
				c.StartLine(), c.EndLine(), string(c.Type()), c.SymbolName(),
				c.Language(), c.Content(), c.HeadingPathString(), vecLit,
			).Scan(&id, &wasInsert); qerr != nil {
				return fmt.Errorf("store: upsert chunk: %w", qerr)
			}
			if wasInsert {
				created++
			} else {
				reused++
			}
			if _, lexec := tx.Exec(ctx, `
INSERT INTO ingestion_chunk_members (job_id, chunk_id)
VALUES ($1, $2)
ON CONFLICT (job_id, chunk_id) DO NOTHING`, jobID, id); lexec != nil {
				return fmt.Errorf("store: link chunk member: %w", lexec)
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return created, reused, nil
}

// CountChunksByJob returns the number of chunks linked to a job (its snapshot's
// membership). Used by tests and consistency checks.
func (s *Store) CountChunksByJob(ctx context.Context, jobID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM ingestion_chunk_members WHERE job_id = $1`, jobID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count chunks by job: %w", err)
	}
	return n, nil
}

// CountChunksByProject returns the number of distinct chunk rows for a project.
// Used to assert NFR-006 (reindex creates zero new chunks).
func (s *Store) CountChunksByProject(ctx context.Context, projectID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM ingestion_chunks WHERE project_id = $1`, projectID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count chunks by project: %w", err)
	}
	return n, nil
}

// CountChunksMissingEmbedding returns the number of a job's chunks with a NULL
// embedding — must always be 0 (INV-006). The embedding column is NOT NULL so this
// is a belt-and-braces audit for AC-089.
func (s *Store) CountChunksMissingEmbedding(ctx context.Context, jobID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
SELECT count(*)
FROM ingestion_chunk_members m
JOIN ingestion_chunks c ON c.id = m.chunk_id
WHERE m.job_id = $1 AND c.embedding IS NULL`, jobID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count missing embeddings: %w", err)
	}
	return n, nil
}

// PreviousSnapshot returns the latest active snapshot of a project whose job
// reached a terminal indexed state (completed or partially_failed) AND actually
// recorded per-file outcomes, excluding excludeJobID (the in-flight reindex job). It
// is the FR-014 incremental baseline. found=false means the project has no usable
// prior snapshot (first index).
//
// The EXISTS file-outcomes guard skips a same-commit FAST-PATH job: that job
// carried every chunk forward without writing any ingestion_file_outcomes rows, so
// its PriorFileHashes would be empty and a subsequent new-commit reindex would
// needlessly re-chunk every file. Skipping it falls back to the most recent job that
// has a populated per-file baseline (whose carried-forward chunks are still linked),
// preserving incrementality across fast-path reindexes (ADR-0005).
func (s *Store) PreviousSnapshot(ctx context.Context, projectID, excludeJobID string) (job.PrevSnapshot, bool, error) {
	var snap job.PrevSnapshot
	err := s.pool.QueryRow(ctx, `
SELECT s.id, s.job_id, s.commit_hash
FROM ingestion_snapshots s
JOIN ingestion_jobs jb ON jb.id = s.job_id
WHERE s.project_id = $1
  AND s.status = 'active'
  AND s.job_id <> $2
  AND jb.status IN ('completed', 'partially_failed')
  AND EXISTS (SELECT 1 FROM ingestion_file_outcomes fo WHERE fo.job_id = s.job_id)
ORDER BY s.created_at DESC, s.id DESC
LIMIT 1`, projectID, excludeJobID).Scan(&snap.SnapshotID, &snap.JobID, &snap.CommitHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return job.PrevSnapshot{}, false, nil
	}
	if err != nil {
		return job.PrevSnapshot{}, false, fmt.Errorf("store: previous snapshot: %w", err)
	}
	return snap, true, nil
}

// PriorFileHashes returns file_path → file content_hash for every file the previous
// job indexed (the per-file delta baseline, ADR-0005). A current file hashing to the
// same value is unchanged and may be carried forward without re-embedding.
func (s *Store) PriorFileHashes(ctx context.Context, prevJobID string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `
SELECT file_path, content_hash
FROM ingestion_file_outcomes
WHERE job_id = $1 AND outcome = 'indexed' AND content_hash IS NOT NULL`, prevJobID)
	if err != nil {
		return nil, fmt.Errorf("store: prior file hashes: %w", err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var path, hash string
		if err := rows.Scan(&path, &hash); err != nil {
			return nil, fmt.Errorf("store: scan prior file hash: %w", err)
		}
		out[path] = hash
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate prior file hashes: %w", err)
	}
	return out, nil
}

// CarryForwardFile links the previous job's chunks for one unchanged file path to
// newJobID, so the new snapshot contains them without re-chunking or re-embedding
// (FR-017, NFR-006). The link is idempotent (ON CONFLICT DO NOTHING). Returns the
// number of chunk memberships added.
func (s *Store) CarryForwardFile(ctx context.Context, newJobID, prevJobID, filePath string) (int, error) {
	tag, err := s.pool.Exec(ctx, `
INSERT INTO ingestion_chunk_members (job_id, chunk_id)
SELECT $1, m.chunk_id
FROM ingestion_chunk_members m
JOIN ingestion_chunks c ON c.id = m.chunk_id
WHERE m.job_id = $2 AND c.file_path = $3
ON CONFLICT (job_id, chunk_id) DO NOTHING`, newJobID, prevJobID, filePath)
	if err != nil {
		return 0, fmt.Errorf("store: carry-forward file %q: %w", filePath, err)
	}
	return int(tag.RowsAffected()), nil
}

// CarryForwardAll links ALL of the previous job's chunks to newJobID — the
// same-commit fast path (AC-040/AC-082): the new snapshot mirrors the prior one
// with zero new chunks and zero embedding calls.
func (s *Store) CarryForwardAll(ctx context.Context, newJobID, prevJobID string) (int, error) {
	tag, err := s.pool.Exec(ctx, `
INSERT INTO ingestion_chunk_members (job_id, chunk_id)
SELECT $1, m.chunk_id
FROM ingestion_chunk_members m
WHERE m.job_id = $2
ON CONFLICT (job_id, chunk_id) DO NOTHING`, newJobID, prevJobID)
	if err != nil {
		return 0, fmt.Errorf("store: carry-forward all: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// CopyFileOutcomes copies the previous job's indexed file-outcome rows to newJobID
// (outcome=indexed, with the prior content_hash and chunk_count) so a carried-forward
// snapshot keeps a COMPLETE per-file delta baseline for the NEXT reindex (FR-014). It
// emits NO event — these rows are pure baseline state, never a FileIndexed (AC-039).
// The same-commit fast path (CarryForwardAll) uses it so its snapshot is not
// outcome-less: PreviousSnapshot's EXISTS-outcomes guard then keeps it usable and
// retention cannot age out the last real baseline. The insert is idempotent (ON
// CONFLICT DO NOTHING). Returns the number of outcome rows copied.
func (s *Store) CopyFileOutcomes(ctx context.Context, newJobID, prevJobID string) (int, error) {
	tag, err := s.pool.Exec(ctx, `
INSERT INTO ingestion_file_outcomes
    (job_id, file_path, outcome, language, chunk_count, content_hash, recorded_at)
SELECT $1, file_path, outcome, language, chunk_count, content_hash, recorded_at
FROM ingestion_file_outcomes
WHERE job_id = $2 AND outcome = 'indexed'
ON CONFLICT (job_id, file_path) DO NOTHING`, newJobID, prevJobID)
	if err != nil {
		return 0, fmt.Errorf("store: copy file outcomes: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// PruneStaleChunks enforces bounded N-snapshot retention (ADR-0018, CMD-014). In a
// single transaction it: (1) ranks the project's active snapshots by recency,
// keeping the most recent Keep (the active snapshot is never pruned); (2) for each
// snapshot beyond the window, deletes the chunks it solely references — those NOT
// present in any retained snapshot (deleted/replaced files) — leaving chunks still
// shared with a retained snapshot intact; (3) marks the snapshot pruned; and (4)
// writes a StaleChunkPruned event per pruned snapshot to the outbox (ADR-0011). It
// is idempotent: already-pruned snapshots are excluded, so re-running prunes nothing.
func (s *Store) PruneStaleChunks(ctx context.Context, p job.PruneParams) (job.PruneStats, error) {
	keep := p.Keep
	if keep < 1 {
		keep = 1
	}
	var stats job.PruneStats
	err := s.withinTx(ctx, func(tx pgx.Tx) error {
		// Snapshot the active window, most-recent first.
		rows, err := tx.Query(ctx, `
SELECT id, job_id
FROM ingestion_snapshots
WHERE project_id = $1 AND status = 'active'
ORDER BY created_at DESC, id DESC`, p.ProjectID)
		if err != nil {
			return fmt.Errorf("store: rank snapshots: %w", err)
		}
		type snapRef struct{ id, jobID string }
		var active []snapRef
		for rows.Next() {
			var sr snapRef
			if err := rows.Scan(&sr.id, &sr.jobID); err != nil {
				rows.Close()
				return fmt.Errorf("store: scan snapshot: %w", err)
			}
			active = append(active, sr)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: iterate snapshots: %w", err)
		}
		if len(active) <= keep {
			return nil // window not exceeded: nothing to prune
		}

		retainedJobIDs := make([]string, 0, keep)
		for _, sr := range active[:keep] {
			retainedJobIDs = append(retainedJobIDs, sr.jobID)
		}
		toPrune := active[keep:]

		now := time.Now().UTC()
		builder := ingevents.NewBuilder(p.JobID, p.TriggerEventID)
		for _, sr := range toPrune {
			// Delete chunks referenced by this pruned snapshot's job but by NO retained
			// snapshot (orphaned by retention). Cascade removes their membership rows;
			// chunks still shared with a retained snapshot are left untouched.
			delRows, err := tx.Query(ctx, `
DELETE FROM ingestion_chunks c
WHERE c.id IN (
        SELECT m.chunk_id FROM ingestion_chunk_members m WHERE m.job_id = $1
      )
  AND NOT EXISTS (
        SELECT 1 FROM ingestion_chunk_members r
        WHERE r.chunk_id = c.id AND r.job_id = ANY($2::uuid[])
      )
RETURNING c.id`, sr.jobID, retainedJobIDs)
			if err != nil {
				return fmt.Errorf("store: delete orphaned chunks: %w", err)
			}
			var prunedIDs []string
			for delRows.Next() {
				var id string
				if err := delRows.Scan(&id); err != nil {
					delRows.Close()
					return fmt.Errorf("store: scan pruned chunk id: %w", err)
				}
				prunedIDs = append(prunedIDs, id)
			}
			delRows.Close()
			if err := delRows.Err(); err != nil {
				return fmt.Errorf("store: iterate pruned chunk ids: %w", err)
			}

			// Drop the pruned snapshot's remaining membership rows (chunks that
			// survived because a retained snapshot still references them).
			if _, err := tx.Exec(ctx,
				`DELETE FROM ingestion_chunk_members WHERE job_id = $1`, sr.jobID); err != nil {
				return fmt.Errorf("store: drop pruned memberships: %w", err)
			}

			// Retire the snapshot (excluded from future retention passes).
			if _, err := tx.Exec(ctx,
				`UPDATE ingestion_snapshots SET status='pruned', pruned_at=$2 WHERE id=$1`,
				sr.id, now); err != nil {
				return fmt.Errorf("store: mark snapshot pruned: %w", err)
			}

			evt, err := builder.StaleChunkPruned(ingevents.StaleChunkPrunedPayload{
				ProjectID:      p.ProjectID,
				SnapshotIDOld:  sr.id,
				SnapshotIDNew:  p.NewSnapshotID,
				PrunedChunkIDs: prunedIDs,
				Count:          len(prunedIDs),
				PrunedAt:       now,
			})
			if err != nil {
				return err
			}
			if err := platformevents.Write(ctx, tx, evt); err != nil {
				return err
			}

			stats.PrunedSnapshots++
			stats.PrunedChunks += len(prunedIDs)
		}
		return nil
	})
	if err != nil {
		return job.PruneStats{}, err
	}
	return stats, nil
}

func (s *Store) withinTx(ctx context.Context, fn func(tx pgx.Tx) error) (err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit tx: %w", err)
	}
	return nil
}

// encodeVector renders a float32 slice as a pgvector literal "[v0,v1,...]".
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

// decodeVector parses a pgvector text literal "[v0,v1,...]" into float32s.
func decodeVector(s string) ([]float32, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	out := make([]float32, len(parts))
	for i, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 32)
		if err != nil {
			return nil, fmt.Errorf("parse element %d: %w", i, err)
		}
		out[i] = float32(f)
	}
	return out, nil
}
