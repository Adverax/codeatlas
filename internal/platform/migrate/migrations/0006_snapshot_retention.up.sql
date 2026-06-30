-- 0006_snapshot_retention.up.sql
-- CTX-002 bounded N-snapshot retention bookkeeping (ADR-0018, CMD-014).
--
-- Incremental reindex (FR-014) keeps the active snapshot plus a bounded number of
-- prior snapshots; older snapshots are pruned by CMD-014, which removes the chunks
-- they orphan (chunks no longer referenced by any retained snapshot) and emits
-- StaleChunkPruned. A snapshot's lifecycle state is tracked here so a pruned
-- snapshot is excluded from the retention window on subsequent reindexes (the prune
-- is idempotent: it only ever considers status='active' snapshots).
--
-- PostgreSQL remains the authoritative chunk store (ADR-0018 db_authoritative): the
-- optional EXT-005 archive cache (COMP-015) caches raw repo archives only and never
-- holds chunk content, so no schema here depends on it.

ALTER TABLE ingestion_snapshots
    ADD COLUMN IF NOT EXISTS status    TEXT        NOT NULL DEFAULT 'active',
    ADD COLUMN IF NOT EXISTS pruned_at TIMESTAMPTZ;

-- A snapshot is either active (within the retention window, serves citation +
-- incremental-reindex baseline) or pruned (its orphaned chunks have been removed).
ALTER TABLE ingestion_snapshots
    DROP CONSTRAINT IF EXISTS ingestion_snapshots_status_chk;
ALTER TABLE ingestion_snapshots
    ADD CONSTRAINT ingestion_snapshots_status_chk
        CHECK (status IN ('active', 'pruned'));

-- A pruned snapshot must carry its prune timestamp (audit of when retention removed
-- it); an active snapshot must not.
ALTER TABLE ingestion_snapshots
    DROP CONSTRAINT IF EXISTS ingestion_snapshots_pruned_at_chk;
ALTER TABLE ingestion_snapshots
    ADD CONSTRAINT ingestion_snapshots_pruned_at_chk
        CHECK ((status = 'pruned') = (pruned_at IS NOT NULL));

-- Retention scans the most-recent active snapshots per project; a partial index over
-- active rows keeps that window query cheap as pruned history accumulates.
CREATE INDEX IF NOT EXISTS idx_ingestion_snapshots_active
    ON ingestion_snapshots (project_id, created_at DESC)
    WHERE status = 'active';
