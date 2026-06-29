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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
)

// Store is the pgx-backed chunk repository over the shared pool.
type Store struct {
	pool *pgxpool.Pool
}

// New builds the chunk store over the shared connection pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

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
