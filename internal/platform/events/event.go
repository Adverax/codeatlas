// Package events implements the transactional outbox and in-process relay that
// form codeatlas's cross-context integration bus (ADR-0011, ADR-0006).
//
// Producers write an Event into the outbox table inside the same ACID
// transaction that mutates their aggregate (no dual write). The Relay polls the
// outbox in monotonic id order, dispatches each event to all subscribers
// registered for its type, and — only when every subscriber succeeds — marks the
// row delivered. Rows are never deleted, so delivery is at-least-once and every
// consumer must be idempotent.
package events

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Event is a domain event flowing through the outbox. Identity and correlation
// fields follow forge:engineering-standards §1 (event_id, event_version,
// correlation_id, causation_id).
type Event struct {
	// ID is the monotonic outbox sequence, assigned by the database on insert.
	// It is zero for an event that has not yet been persisted.
	ID int64
	// EventID is a globally unique idempotency key for this event.
	EventID string
	// EventType is the routing key subscribers register against (e.g.
	// "project.repository_connected").
	EventType string
	// EventVersion is the schema version of Payload, defaulting to 1.
	EventVersion int
	// AggregateType / AggregateID identify the originating aggregate; per-aggregate
	// ordering is preserved by the monotonic ID.
	AggregateType string
	AggregateID   string
	// Payload is the JSON-serialised event body.
	Payload json.RawMessage
	// CorrelationID ties together all events in one logical flow; CausationID is
	// the EventID of the event that directly caused this one.
	CorrelationID string
	CausationID   string
	OccurredAt    time.Time
}

// Validate checks the event carries the minimum identity required to be routed
// and deduplicated.
func (e Event) Validate() error {
	if e.EventID == "" {
		return fmt.Errorf("events: event_id is required")
	}
	if _, err := uuid.Parse(e.EventID); err != nil {
		return fmt.Errorf("events: event_id must be a valid UUID: %w", err)
	}
	if e.EventType == "" {
		return fmt.Errorf("events: event_type is required")
	}
	if e.AggregateType == "" || e.AggregateID == "" {
		return fmt.Errorf("events: aggregate_type and aggregate_id are required")
	}
	if len(e.Payload) == 0 {
		return fmt.Errorf("events: payload is required")
	}
	if !json.Valid(e.Payload) {
		return fmt.Errorf("events: payload is not valid JSON")
	}
	return nil
}

// withDefaults returns a copy with derived fields filled in.
func (e Event) withDefaults() Event {
	if e.EventVersion == 0 {
		e.EventVersion = 1
	}
	if e.OccurredAt.IsZero() {
		e.OccurredAt = time.Now().UTC()
	}
	return e
}
