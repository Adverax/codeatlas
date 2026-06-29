-- 0001_extensions.up.sql
-- Enable the pgvector extension (ADR-0013 hybrid search backend). The compose
-- image is pgvector/pgvector:pg16, which ships the extension; this makes it
-- available in the application database.
CREATE EXTENSION IF NOT EXISTS vector;
