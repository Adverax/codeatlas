-- 0006_snapshot_retention.down.sql
-- Reverse 0006_snapshot_retention.up.sql.

DROP INDEX IF EXISTS idx_ingestion_snapshots_active;

ALTER TABLE ingestion_snapshots
    DROP CONSTRAINT IF EXISTS ingestion_snapshots_pruned_at_chk;
ALTER TABLE ingestion_snapshots
    DROP CONSTRAINT IF EXISTS ingestion_snapshots_status_chk;

ALTER TABLE ingestion_snapshots
    DROP COLUMN IF EXISTS pruned_at,
    DROP COLUMN IF EXISTS status;
