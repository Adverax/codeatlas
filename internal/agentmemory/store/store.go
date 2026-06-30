// Package store implements the Memory Store / Citation Validator (COMP-026) of the
// CTX-004 Agent Memory bounded context: the pgx-backed persistence adapter for the
// AgentMemory aggregate (AGG-005) and the citation cross-check against the shared
// chunk schema.
//
// It satisfies three ports without importing another bounded context (NFR-007):
//   - service.Repository — idempotent Upsert of entries (AC-067);
//   - service.CitationValidator — ExistingChunks reads ingestion_chunks directly
//     via SQL on the shared schema (ADR-0007 shared_db; a read, never a write);
//   - api.RetrievalPort — QueryMemories by project/type/keyword for CTX-003.
//
// INV-011 is upheld jointly with the service: an entry is only ever upserted with
// a confirmed citation set. Citations live in their own table so that when a chunk
// is pruned by snapshot retention they can be marked stale (MarkCitationsStale)
// while the memory entry itself is retained.
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/adverax/codeatlas/internal/agentmemory/api"
	"github.com/adverax/codeatlas/internal/agentmemory/memory"
	"github.com/adverax/codeatlas/internal/agentmemory/service"
)

// Store is the pgx-backed agent-memory repository over the shared pool.
type Store struct {
	pool *pgxpool.Pool
}

// Compile-time assertions that Store satisfies the three context ports.
var (
	_ service.Repository        = (*Store)(nil)
	_ service.CitationValidator = (*Store)(nil)
	_ api.RetrievalPort         = (*Store)(nil)
)

// New builds the agent-memory store over the shared connection pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// ExistingChunks returns the subset of chunkIDs that exist for projectID,
// reading the shared ingestion_chunks table directly (ADR-0007 shared_db read).
// Non-UUID ids are treated as non-existent rather than erroring, so a bogus
// citation is simply dropped by the caller (INV-011).
func (s *Store) ExistingChunks(ctx context.Context, projectID string, chunkIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(chunkIDs))
	valid := make([]string, 0, len(chunkIDs))
	for _, id := range chunkIDs {
		if _, err := uuid.Parse(id); err == nil {
			valid = append(valid, id)
		}
	}
	if len(valid) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id::text FROM ingestion_chunks WHERE project_id = $1 AND id = ANY($2::uuid[])`,
		projectID, valid)
	if err != nil {
		return nil, fmt.Errorf("store: existing chunks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: scan chunk id: %w", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate chunk ids: %w", err)
	}
	return out, nil
}

// Upsert idempotently persists an entry. On conflict with an existing
// (project_id, content_hash, source_key) row it refreshes updated_at, confidence
// and memory_type (latest store wins, so the DB agrees with the returned Entry)
// and reports created=false (AC-067) — no duplicate row is created. Citations are
// (re)inserted in the same transaction and any previously-stale citation that is
// re-confirmed by this store is un-staled.
func (s *Store) Upsert(ctx context.Context, e memory.Entry) (memory.Entry, bool, error) {
	id := e.ID()
	if id == "" {
		id = uuid.NewString()
	}

	var (
		storedID  string
		createdAt = e.CreatedAt()
		updatedAt = e.UpdatedAt()
		created   bool
	)
	err := s.withinTx(ctx, func(tx pgx.Tx) error {
		// xmax = 0 on the returned row iff this statement INSERTed it.
		if qerr := tx.QueryRow(ctx, `
INSERT INTO agent_memory
    (id, project_id, memory_type, content, confidence, content_hash, source_key)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (project_id, content_hash, source_key)
    DO UPDATE SET updated_at = now(),
                  confidence = EXCLUDED.confidence,
                  memory_type = EXCLUDED.memory_type
RETURNING id::text, created_at, updated_at, (xmax = 0) AS inserted`,
			id, e.ProjectID(), string(e.Type()), e.Content(), string(e.Confidence()),
			e.ContentHash(), e.SourceKey(),
		).Scan(&storedID, &createdAt, &updatedAt, &created); qerr != nil {
			return fmt.Errorf("store: upsert agent memory: %w", qerr)
		}

		for _, c := range e.Citations() {
			if c.ChunkID == "" {
				continue // external-only citations are not chunk-tracked
			}
			if _, cerr := tx.Exec(ctx, `
INSERT INTO agent_memory_citations (memory_id, chunk_id, stale)
VALUES ($1, $2, false)
ON CONFLICT (memory_id, chunk_id) DO UPDATE SET stale = false`, storedID, c.ChunkID); cerr != nil {
				return fmt.Errorf("store: insert citation: %w", cerr)
			}
		}
		return nil
	})
	if err != nil {
		return memory.Entry{}, false, err
	}

	stored := memory.Rehydrate(memory.RehydrateParams{
		ID:          storedID,
		ProjectID:   e.ProjectID(),
		Type:        e.Type(),
		Content:     e.Content(),
		Confidence:  e.Confidence(),
		Citations:   e.Citations(),
		ContentHash: e.ContentHash(),
		SourceKey:   e.SourceKey(),
		CreatedAt:   createdAt,
		UpdatedAt:   updatedAt,
	})
	return stored, created, nil
}

// QueryMemories returns a project's memory entries filtered by type and/or
// keyword, ordered most-recently-updated first (api.RetrievalPort). Citations are
// loaded for the matched entries in a single follow-up query.
func (s *Store) QueryMemories(ctx context.Context, q api.Query) ([]memory.Entry, error) {
	rows, err := s.pool.Query(ctx, `
SELECT id::text, project_id::text, memory_type, content, confidence,
       content_hash, source_key, created_at, updated_at
FROM agent_memory
WHERE project_id = $1
  AND ($2::text[] IS NULL OR memory_type = ANY($2))
  AND ($3 = '' OR content ILIKE '%' || $3 || '%')
ORDER BY updated_at DESC, id DESC
LIMIT $4`,
		q.ProjectID, q.TypeStrings(), q.Keyword, q.EffectiveLimit())
	if err != nil {
		return nil, fmt.Errorf("store: query memories: %w", err)
	}
	defer rows.Close()

	var (
		params []memory.RehydrateParams
		ids    []string
	)
	for rows.Next() {
		var rp memory.RehydrateParams
		var mt, conf string
		if serr := rows.Scan(&rp.ID, &rp.ProjectID, &mt, &rp.Content, &conf,
			&rp.ContentHash, &rp.SourceKey, &rp.CreatedAt, &rp.UpdatedAt); serr != nil {
			return nil, fmt.Errorf("store: scan memory: %w", serr)
		}
		rp.Type = memory.MemoryType(mt)
		rp.Confidence = memory.Confidence(conf)
		params = append(params, rp)
		ids = append(ids, rp.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate memories: %w", err)
	}

	citations, err := s.loadCitations(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]memory.Entry, 0, len(params))
	for _, rp := range params {
		rp.Citations = citations[rp.ID]
		out = append(out, memory.Rehydrate(rp))
	}
	return out, nil
}

func (s *Store) loadCitations(ctx context.Context, memoryIDs []string) (map[string][]memory.SourceCitation, error) {
	out := make(map[string][]memory.SourceCitation, len(memoryIDs))
	if len(memoryIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT memory_id::text, chunk_id::text, stale FROM agent_memory_citations WHERE memory_id = ANY($1::uuid[])`,
		memoryIDs)
	if err != nil {
		return nil, fmt.Errorf("store: load citations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var memID, chunkID string
		var stale bool
		if serr := rows.Scan(&memID, &chunkID, &stale); serr != nil {
			return nil, fmt.Errorf("store: scan citation: %w", serr)
		}
		out[memID] = append(out[memID], memory.SourceCitation{ChunkID: chunkID, Stale: stale})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate citations: %w", err)
	}
	return out, nil
}

// MarkCitationsStale flags every citation that references one of chunkIDs as stale
// (a chunk was pruned by snapshot retention). The memory entries themselves are
// retained (COMP-026). Returns the number of citation rows updated.
func (s *Store) MarkCitationsStale(ctx context.Context, chunkIDs []string) (int, error) {
	if len(chunkIDs) == 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE agent_memory_citations SET stale = true WHERE chunk_id = ANY($1::uuid[]) AND stale = false`,
		chunkIDs)
	if err != nil {
		return 0, fmt.Errorf("store: mark citations stale: %w", err)
	}
	return int(tag.RowsAffected()), nil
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

// ErrNotFound is returned by lookups that find no matching entry.
var ErrNotFound = errors.New("store: agent memory not found")
