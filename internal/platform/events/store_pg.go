package events

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore is the PostgreSQL-backed outbox Store used by the relay in production.
type PgStore struct {
	pool *pgxpool.Pool
}

// NewPgStore returns a Store backed by the shared connection pool.
func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool}
}

const fetchUndeliveredSQL = `
SELECT id, event_id, event_type, event_version, aggregate_type, aggregate_id,
       payload, COALESCE(correlation_id, ''), COALESCE(causation_id, ''), occurred_at
FROM outbox_events
WHERE delivered_at IS NULL
ORDER BY id ASC
LIMIT $1`

// FetchUndelivered returns up to limit undelivered events in monotonic id order.
func (s *PgStore) FetchUndelivered(ctx context.Context, limit int) ([]Event, error) {
	rows, err := s.pool.Query(ctx, fetchUndeliveredSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("query outbox: %w", err)
	}
	defer rows.Close()

	var out []Event
	for rows.Next() {
		var e Event
		var payload []byte
		if err := rows.Scan(
			&e.ID, &e.EventID, &e.EventType, &e.EventVersion, &e.AggregateType,
			&e.AggregateID, &payload, &e.CorrelationID, &e.CausationID, &e.OccurredAt,
		); err != nil {
			return nil, fmt.Errorf("scan outbox row: %w", err)
		}
		e.Payload = payload
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate outbox rows: %w", err)
	}
	return out, nil
}

// MarkDelivered stamps delivered_at for the given ids in one statement. Rows are
// updated, never deleted, so delivery remains auditable and idempotent.
func (s *PgStore) MarkDelivered(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE outbox_events SET delivered_at = now() WHERE id = ANY($1) AND delivered_at IS NULL`,
		ids,
	)
	if err != nil {
		return fmt.Errorf("mark delivered: %w", err)
	}
	return nil
}

// RecordFailure increments the attempt counter for a failed delivery and
// returns the new counter value so the caller can detect poison messages.
func (s *PgStore) RecordFailure(ctx context.Context, id int64) (int, error) {
	var attempts int
	err := s.pool.QueryRow(ctx,
		`UPDATE outbox_events SET attempts = attempts + 1 WHERE id = $1 RETURNING attempts`, id,
	).Scan(&attempts)
	if err != nil {
		return 0, fmt.Errorf("record failure: %w", err)
	}
	return attempts, nil
}
