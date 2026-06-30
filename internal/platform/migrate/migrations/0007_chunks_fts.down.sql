-- 0007_chunks_fts.down.sql
-- Reverse 0007_chunks_fts.up.sql: drop the GIN index then the generated tsvector
-- column. Fully reversible (CARD-008); the chunk content/symbol columns and the
-- pgvector HNSW index from 0005 are untouched.
DROP INDEX IF EXISTS idx_ingestion_chunks_content_tsv;
ALTER TABLE ingestion_chunks DROP COLUMN IF EXISTS content_tsv;
