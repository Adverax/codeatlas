-- 0007_chunks_fts.up.sql
-- CARD-008 / ADR-0013 (postgres_native_hybrid): add the KEYWORD (full-text search)
-- side of hybrid retrieval to the CTX-002-owned ingestion_chunks table.
--
-- Cross-context note (ADR-0007, shared_db): CTX-003 (Retrieval) owns hybrid search
-- but does NOT own the chunks table. Because the chunk schema is shared, the FTS
-- column + GIN index live alongside the existing pgvector HNSW index on the same
-- table; both indexes are maintained automatically by the chunk lifecycle, so no
-- dual-write synchronisation is needed (ADR-0013, positive consequence).
--
-- Identifier-aware tokenisation (FR-011, AC-031/AC-032): the default PostgreSQL
-- text-search parser splits on '_' and lower-cases tokens, so a SQL table name
-- like `ledger_entries` indexes as {ledger, entries} and a query for the same
-- identifier produces the same lexemes — exact identifiers are therefore findable
-- via the keyword side even when vector similarity is weak. camelCase identifiers
-- (`reconcilePayments`, `PaymentWebhookHandler`) are kept as a single lower-cased
-- lexeme on both the index and the query side, so they match exactly. The
-- symbol_name is weighted 'A' (above content 'B') so a chunk whose ENCLOSING symbol
-- is the queried identifier outranks an incidental mention in body text.
--
-- The column is a STORED GENERATED column over the 2-arg, IMMUTABLE form of
-- to_tsvector(regconfig, text). Adding a STORED generated column computes the value
-- for every EXISTING row during this ALTER, so the backfill is automatic and the
-- value is recomputed by PostgreSQL on every future INSERT/UPDATE — no trigger and
-- no application-side maintenance (NFR-006 idempotency preserved).

ALTER TABLE ingestion_chunks
    ADD COLUMN IF NOT EXISTS content_tsv tsvector
    GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(symbol_name, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(content, '')), 'B')
    ) STORED;

-- GIN index over the tsvector: serves the FTS `@@` match in the hybrid query's
-- keyword branch (ADR-0013 single round-trip). Sits beside the HNSW embedding
-- index from 0005 so one SQL statement can use BOTH index types.
CREATE INDEX IF NOT EXISTS idx_ingestion_chunks_content_tsv
    ON ingestion_chunks USING gin (content_tsv);
