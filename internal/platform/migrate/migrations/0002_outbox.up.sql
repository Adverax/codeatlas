-- 0002_outbox.up.sql
-- Transactional outbox for cross-context domain events (ADR-0011).
-- Producers insert rows in the same ACID transaction as their aggregate change;
-- the relay polls in monotonic `id` order and marks rows delivered (never
-- deletes them), giving at-least-once delivery with per-aggregate ordering.

CREATE TABLE IF NOT EXISTS outbox_events (
    id             BIGSERIAL PRIMARY KEY,          -- monotonic global/per-aggregate sequence
    event_id       UUID        NOT NULL UNIQUE,    -- idempotency key
    event_type     TEXT        NOT NULL,           -- relay routing key
    event_version  INTEGER     NOT NULL DEFAULT 1,
    aggregate_type TEXT        NOT NULL,
    aggregate_id   TEXT        NOT NULL,
    payload        JSONB       NOT NULL,
    correlation_id TEXT,
    causation_id   TEXT,
    occurred_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    delivered_at   TIMESTAMPTZ,                    -- NULL => undelivered
    attempts       INTEGER     NOT NULL DEFAULT 0
);

-- Partial index keeps the relay's "undelivered, in order" scan cheap as the
-- table grows with delivered (retained) rows.
CREATE INDEX IF NOT EXISTS idx_outbox_undelivered
    ON outbox_events (id)
    WHERE delivered_at IS NULL;

-- Supports per-aggregate ordering queries and debugging.
CREATE INDEX IF NOT EXISTS idx_outbox_aggregate
    ON outbox_events (aggregate_type, aggregate_id, id);
