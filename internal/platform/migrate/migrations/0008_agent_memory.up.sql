-- 0008_agent_memory.up.sql
-- CTX-004 Agent Memory (AGG-005), COMP-024/025/026 — stable, source-confirmed
-- project knowledge persisted across conversations (FR-022, ADR-0008).
--
-- INV-011: a memory entry is never persisted without at least one source
-- citation. Citations live in agent_memory_citations (one row per chunk
-- reference) so a citation can be marked stale when its chunk is pruned by
-- snapshot retention WITHOUT deleting the memory entry (ADR-0018, COMP-026).
-- There is deliberately NO foreign key from agent_memory_citations.chunk_id to
-- ingestion_chunks: a hard FK with ON DELETE CASCADE would erase the citation
-- (and threaten INV-011 retention) when retention prunes the chunk. CTX-004
-- only READS the shared chunk schema (ADR-0007); citation liveness is tracked by
-- the stale flag instead.
--
-- INV-012 / AC-067: (project_id, content_hash, source_key) is unique so storing
-- the same content+source combination is idempotent (refresh updated_at, never a
-- duplicate row). content_hash and source_key are computed in the domain
-- aggregate (sha256 of normalised content; sha256 of the sorted citation set).

CREATE TABLE IF NOT EXISTS agent_memory (
    id           UUID        PRIMARY KEY,
    project_id   UUID        NOT NULL,
    memory_type  TEXT        NOT NULL,
    content      TEXT        NOT NULL,
    confidence   TEXT        NOT NULL,
    content_hash TEXT        NOT NULL,
    source_key   TEXT        NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT agent_memory_idem_uniq UNIQUE (project_id, content_hash, source_key)
);

-- COMP-025 retrieval path: query a project's memory by type (and recency).
CREATE INDEX IF NOT EXISTS idx_agent_memory_project_type
    ON agent_memory (project_id, memory_type);

CREATE INDEX IF NOT EXISTS idx_agent_memory_project_updated
    ON agent_memory (project_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS agent_memory_citations (
    memory_id UUID    NOT NULL REFERENCES agent_memory (id) ON DELETE CASCADE,
    chunk_id  UUID    NOT NULL,
    stale     BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY (memory_id, chunk_id)
);

-- Mark-stale path: locate every citation of a pruned chunk.
CREATE INDEX IF NOT EXISTS idx_agent_memory_citations_chunk
    ON agent_memory_citations (chunk_id);
