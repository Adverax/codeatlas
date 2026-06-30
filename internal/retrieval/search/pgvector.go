package search

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PgVectorStore is the ADR-0007 shared_db read model: it reads the chunk and
// embedding TABLES that CTX-002 owns (ingestion_chunks, ingestion_chunk_members,
// ingestion_snapshots) directly via SQL, satisfying VectorStore. It never imports
// CTX-002's Go packages (NFR-007) and never writes these tables.
type PgVectorStore struct {
	pool *pgxpool.Pool
}

// NewPgVectorStore builds the pgvector read model over the shared pool.
func NewPgVectorStore(pool *pgxpool.Pool) *PgVectorStore { return &PgVectorStore{pool: pool} }

// activeSnapshotCTE resolves the project's most recent snapshot (active), or the
// explicitly pinned snapshot when q.SnapshotID is set. ingestion_snapshots.job_id
// is 1:1 with a completed ingestion job, and "chunks in snapshot S" is the set of
// ingestion_chunk_members rows with that job_id (per 0005_chunks.up.sql).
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
ORDER BY c.embedding <=> $3::vector
LIMIT $4`

// SearchByVector runs the HNSW cosine ANN query (ADR-0013). pgvector's <=> is the
// cosine distance operator; ordering by it ascending yields nearest-first, and the
// HNSW index on (embedding vector_cosine_ops) serves the ORDER BY ... LIMIT in a
// single round-trip (ADR-0007, NFR-003). Similarity is reported as 1 - distance.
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

	rows, err := s.pool.Query(ctx, searchSQL, q.ProjectID, q.SnapshotID, lit, topK)
	if err != nil {
		return nil, fmt.Errorf("pgvector: query: %w", err)
	}
	defer rows.Close()

	var hits []ChunkHit
	for rows.Next() {
		var h ChunkHit
		if err := rows.Scan(
			&h.ChunkID, &h.FilePath, &h.StartLine, &h.EndLine, &h.SymbolName,
			&h.Language, &h.ChunkType, &h.Content, &h.SnapshotID, &h.CommitHash, &h.Score,
		); err != nil {
			return nil, fmt.Errorf("pgvector: scan: %w", err)
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pgvector: rows: %w", err)
	}
	return hits, nil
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
