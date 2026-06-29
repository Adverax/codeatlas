package events

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

const insertOutboxSQL = `
INSERT INTO outbox_events
    (event_id, event_type, event_version, aggregate_type, aggregate_id,
     payload, correlation_id, causation_id, occurred_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (event_id) DO NOTHING`

// Write persists a single event into the outbox using the supplied transaction.
// Pass the aggregate's pgx.Tx so the event commits atomically with the state
// change (ADR-0011, no dual write). The ON CONFLICT clause makes a retried Write
// idempotent on event_id.
func Write(ctx context.Context, tx pgx.Tx, e Event) error {
	e = e.withDefaults()
	if err := e.Validate(); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, insertOutboxSQL,
		e.EventID, e.EventType, e.EventVersion, e.AggregateType, e.AggregateID,
		[]byte(e.Payload), nullable(e.CorrelationID), nullable(e.CausationID), e.OccurredAt,
	)
	if err != nil {
		return fmt.Errorf("events: insert outbox row: %w", err)
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
