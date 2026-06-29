-- 0005_chunks.down.sql
-- Reverse 0005_chunks.up.sql (drop in FK-dependency order).
DROP TABLE IF EXISTS ingestion_chunk_members;
DROP TABLE IF EXISTS ingestion_chunks;
