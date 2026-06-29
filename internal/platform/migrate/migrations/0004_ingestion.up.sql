-- 0004_ingestion.up.sql
-- CTX-002 Ingestion schema (AGG-002 IngestionJob + per-file outcomes + the
-- snapshot a completed job references).
--
-- INV-003 terminal-state-frozen and INV-005 completed⇒non-null snapshot_id are
-- backed by CHECK constraints here; INV-004 (every failed file recorded with
-- file_path, parser, error_message, timestamp before completion) is backed by the
-- ingestion_file_outcomes table plus a row-level CHECK on failed rows.

CREATE TABLE IF NOT EXISTS ingestion_jobs (
    id                 UUID        PRIMARY KEY,
    project_id         UUID        NOT NULL,
    -- Unique trigger id makes consumption idempotent: a redelivered
    -- RepositoryConnected/ReindexTriggered cannot start a second job.
    trigger_event_id   UUID        NOT NULL UNIQUE,
    trigger_reason     TEXT        NOT NULL,
    repository_url     TEXT        NOT NULL DEFAULT '',
    branch             TEXT        NOT NULL DEFAULT '',
    commit_hash        TEXT        NOT NULL DEFAULT '',
    status             TEXT        NOT NULL DEFAULT 'pending',
    snapshot_id        UUID,
    files_indexed      INTEGER     NOT NULL DEFAULT 0,
    files_skipped      INTEGER     NOT NULL DEFAULT 0,
    files_failed       INTEGER     NOT NULL DEFAULT 0,
    chunks_created     INTEGER     NOT NULL DEFAULT 0,
    embeddings_created INTEGER     NOT NULL DEFAULT 0,
    embeddings_reused  INTEGER     NOT NULL DEFAULT 0,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at         TIMESTAMPTZ,
    completed_at       TIMESTAMPTZ,
    CONSTRAINT ingestion_jobs_status_chk
        CHECK (status IN ('pending', 'running', 'completed', 'partially_failed', 'failed')),
    CONSTRAINT ingestion_jobs_trigger_chk
        CHECK (trigger_reason IN ('repository_connected', 'reindex_triggered')),
    -- INV-005: a completed job must carry a non-null snapshot_id.
    CONSTRAINT ingestion_jobs_completed_snapshot_chk
        CHECK (status <> 'completed' OR snapshot_id IS NOT NULL)
);

CREATE INDEX IF NOT EXISTS idx_ingestion_jobs_project
    ON ingestion_jobs (project_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_ingestion_jobs_status
    ON ingestion_jobs (status);

CREATE TABLE IF NOT EXISTS ingestion_file_outcomes (
    id            BIGSERIAL   PRIMARY KEY,
    job_id        UUID        NOT NULL REFERENCES ingestion_jobs (id) ON DELETE CASCADE,
    file_path     TEXT        NOT NULL,
    outcome       TEXT        NOT NULL,   -- indexed|skipped|failed
    language      TEXT,
    parser        TEXT,
    skip_reason   TEXT,                   -- excluded|secret_detected|binary|generated|empty
    error_message TEXT,
    -- secret_type is the EVT-010 classification; the secret VALUE is never stored
    -- (INV-008, NFR-005).
    secret_type   TEXT,
    chunk_count   INTEGER     NOT NULL DEFAULT 0,
    content_hash  TEXT,
    recorded_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT ingestion_file_outcomes_outcome_chk
        CHECK (outcome IN ('indexed', 'skipped', 'failed')),
    -- INV-004: a failed file record must carry file_path, parser and error_message.
    CONSTRAINT ingestion_file_outcomes_failed_complete_chk
        CHECK (outcome <> 'failed'
               OR (file_path <> '' AND parser IS NOT NULL AND error_message IS NOT NULL)),
    -- Single-writer backstop: a file may be recorded at most once per job, so a
    -- re-processed file after a lapsed-claim re-queue (ADR-0015 visibility timeout)
    -- cannot double-record an outcome. The adapter inserts ON CONFLICT DO NOTHING.
    CONSTRAINT ingestion_file_outcomes_job_path_uniq
        UNIQUE (job_id, file_path)
);

CREATE INDEX IF NOT EXISTS idx_ingestion_file_outcomes_job
    ON ingestion_file_outcomes (job_id);

-- Minimal snapshot model: the immutable result a completed IngestionJob produces
-- (ADR-0015 job→snapshot relationship). Extended by the snapshot card (ADR-0018).
CREATE TABLE IF NOT EXISTS ingestion_snapshots (
    id          UUID        PRIMARY KEY,
    project_id  UUID        NOT NULL,
    job_id      UUID        NOT NULL REFERENCES ingestion_jobs (id) ON DELETE CASCADE,
    commit_hash TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_ingestion_snapshots_project
    ON ingestion_snapshots (project_id, created_at DESC);
