-- 0005_chunks.up.sql
-- CTX-002 Chunk & Snapshot Repository (AGG-003 Chunk + embeddings), COMP-014.
--
-- Chunks are content-addressed within a project: the UNIQUE (project_id,
-- content_hash) constraint enforces INV-007 (within a snapshot no two chunks share
-- a content_hash) and makes re-indexing the same commit idempotent — an unchanged
-- chunk re-inserts nothing (NFR-006). The embedding is an inline NOT NULL pgvector
-- column (ADR-0013), so every persisted chunk has exactly one embedding (INV-006).
-- A chunk's membership of a job — and therefore of the snapshot a completed job
-- references (ingestion_snapshots.job_id) — is recorded in
-- ingestion_chunk_members, so a reused chunk is linked across snapshots rather than
-- copied.

CREATE TABLE IF NOT EXISTS ingestion_chunks (
    id           UUID         PRIMARY KEY,
    project_id   UUID         NOT NULL,
    content_hash TEXT         NOT NULL,
    file_path    TEXT         NOT NULL,
    start_line   INTEGER      NOT NULL DEFAULT 0,
    end_line     INTEGER      NOT NULL DEFAULT 0,
    chunk_type   TEXT         NOT NULL,
    symbol_name  TEXT         NOT NULL DEFAULT '',
    language     TEXT         NOT NULL DEFAULT '',
    content      TEXT         NOT NULL,
    heading_path TEXT         NOT NULL DEFAULT '',
    -- INV-006: exactly one embedding per chunk (NOT NULL inline vector).
    -- COUPLING: vector(1536) is tied to embed.Dim = 1536 in
    -- internal/ingestion/embed/hash_embedder.go. If you change the embedding model
    -- to one that returns a different number of dimensions (e.g.
    -- text-embedding-3-large = 3072), you MUST add a new migration to ALTER the
    -- column width and update embed.Dim accordingly. The runtime will reject any
    -- model returning a mismatched dimension with a non-retryable error.
    embedding    vector(1536) NOT NULL,
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    -- INV-007: content_hash is unique within a project (and therefore within any
    -- snapshot of that project); a duplicate signals reuse, never a second row.
    CONSTRAINT ingestion_chunks_project_hash_uniq UNIQUE (project_id, content_hash)
);

-- ADR-0005: efficient reuse lookup during ingestion (project_id, content_hash).
CREATE INDEX IF NOT EXISTS idx_ingestion_chunks_project_hash
    ON ingestion_chunks (project_id, content_hash);

CREATE INDEX IF NOT EXISTS idx_ingestion_chunks_file
    ON ingestion_chunks (project_id, file_path);

-- ADR-0013: HNSW index on the embedding so CARD-006 vector search is fast. Cosine
-- distance is the default similarity for normalised embeddings; FTS/hybrid tuning
-- (the GIN/tsvector side) is CARD-008.
CREATE INDEX IF NOT EXISTS idx_ingestion_chunks_embedding_hnsw
    ON ingestion_chunks USING hnsw (embedding vector_cosine_ops);

-- Snapshot membership keyed by job_id (ingestion_snapshots.job_id is 1:1 with a
-- completed job, so "chunks in snapshot S" = members WHERE job_id = S.job_id). A
-- reused chunk gets a new membership row; the chunk row itself is shared.
CREATE TABLE IF NOT EXISTS ingestion_chunk_members (
    job_id   UUID NOT NULL,
    chunk_id UUID NOT NULL REFERENCES ingestion_chunks (id) ON DELETE CASCADE,
    PRIMARY KEY (job_id, chunk_id)
);

CREATE INDEX IF NOT EXISTS idx_ingestion_chunk_members_chunk
    ON ingestion_chunk_members (chunk_id);
