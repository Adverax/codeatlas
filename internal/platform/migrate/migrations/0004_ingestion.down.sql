-- 0004_ingestion.down.sql
-- Reverts the CTX-002 ingestion schema. Drop children before parents.

DROP TABLE IF EXISTS ingestion_snapshots;
DROP TABLE IF EXISTS ingestion_file_outcomes;
DROP TABLE IF EXISTS ingestion_jobs;
