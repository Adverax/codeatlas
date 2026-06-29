package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Handler reacts to a delivered event. It must be idempotent: the relay
// guarantees at-least-once delivery, so the same event may be handled more than
// once (e.g. after a relay restart). Returning a non-nil error leaves the event
// undelivered for a later retry.
type Handler func(ctx context.Context, e Event) error

// wildcard subscribers receive every event regardless of type. Used by the
// Platform Observability context (CTX-006) for telemetry fan-out (ADR-0011).
const wildcard = "*"

// failureThreshold is the number of delivery attempts at which the relay emits
// a warning log so operators can detect permanently failing (poison) events.
// A full dead-letter mechanism is deferred to a later card.
const failureThreshold = 5

// Metrics is the optional telemetry sink the relay reports delivery outcomes to.
// It is satisfied by the CTX-006 observability library (an adapter over
// internal/observability/metrics) and is kept as a local interface so the
// platform foundation carries no dependency on the observability package.
// Implementations must be safe for concurrent use and must never block or panic
// (NFR-009): a failing telemetry sink must not affect event delivery.
type Metrics interface {
	// EventDelivered is called once per successfully dispatched event.
	EventDelivered(eventType string)
	// EventFailed is called once per failed delivery attempt.
	EventFailed(eventType string)
}

// Store is the persistence surface the relay polls. The pgx-backed
// implementation lives in store_pg.go; tests supply an in-memory fake.
type Store interface {
	// FetchUndelivered returns up to limit undelivered events in monotonic id
	// (per-aggregate) order.
	FetchUndelivered(ctx context.Context, limit int) ([]Event, error)
	// MarkDelivered marks the given outbox ids delivered (not deleted).
	MarkDelivered(ctx context.Context, ids []int64) error
	// RecordFailure increments the delivery attempt counter for an event and
	// returns the new counter value so callers can detect poison messages.
	RecordFailure(ctx context.Context, id int64) (int, error)
}

// Relay polls the outbox Store and dispatches events to registered subscribers.
// Subscriptions must be registered before Run is called; the registry is
// goroutine-safe for concurrent reads during dispatch.
type Relay struct {
	store        Store
	pollInterval time.Duration
	batchSize    int
	logger       *slog.Logger
	metrics      Metrics

	mu   sync.RWMutex
	subs map[string][]Handler
}

// UseMetrics attaches a telemetry sink that records per-event delivery outcomes
// (NFR-009). It is optional; a relay with no metrics sink behaves identically
// minus the counters. Call before Run.
func (r *Relay) UseMetrics(m Metrics) { r.metrics = m }

func (r *Relay) recordDelivered(eventType string) {
	if r.metrics != nil {
		r.metrics.EventDelivered(eventType)
	}
}

func (r *Relay) recordFailed(eventType string) {
	if r.metrics != nil {
		r.metrics.EventFailed(eventType)
	}
}

// NewRelay constructs a relay. pollInterval and batchSize must be > 0 (validated
// by config). A nil logger defaults to slog.Default().
func NewRelay(store Store, pollInterval time.Duration, batchSize int, logger *slog.Logger) *Relay {
	if logger == nil {
		logger = slog.Default()
	}
	return &Relay{
		store:        store,
		pollInterval: pollInterval,
		batchSize:    batchSize,
		logger:       logger,
		subs:         make(map[string][]Handler),
	}
}

// Subscribe registers a handler for a specific event type. Use "*" to receive
// every event (observability fan-out). Multiple handlers per type are allowed
// and invoked in registration order.
func (r *Relay) Subscribe(eventType string, h Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subs[eventType] = append(r.subs[eventType], h)
}

func (r *Relay) handlersFor(eventType string) []Handler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Handler, 0, len(r.subs[eventType])+len(r.subs[wildcard]))
	out = append(out, r.subs[eventType]...)
	out = append(out, r.subs[wildcard]...)
	return out
}

// Run polls the outbox until ctx is cancelled, returning ctx.Err() on shutdown.
// A poll error is logged and retried on the next tick rather than aborting the
// relay (the outbox is durable; transient store errors must not kill delivery).
func (r *Relay) Run(ctx context.Context) error {
	r.logger.Info("outbox relay started",
		slog.Duration("poll_interval", r.pollInterval),
		slog.Int("batch_size", r.batchSize))

	ticker := time.NewTicker(r.pollInterval)
	defer ticker.Stop()

	for {
		// Drain eagerly on start and after each tick so a burst of events is not
		// throttled to one batch per interval.
		if _, err := r.PollOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			r.logger.Error("outbox poll failed", slog.Any("error", err))
		}

		select {
		case <-ctx.Done():
			r.logger.Info("outbox relay stopped", slog.Any("reason", ctx.Err()))
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// PollOnce fetches one batch, dispatches it, and persists the outcome. It
// returns the number of events successfully delivered. Exposed for the
// integration test and for callers that want to drive the relay manually.
func (r *Relay) PollOnce(ctx context.Context) (int, error) {
	batch, err := r.store.FetchUndelivered(ctx, r.batchSize)
	if err != nil {
		return 0, fmt.Errorf("fetch undelivered: %w", err)
	}
	if len(batch) == 0 {
		return 0, nil
	}

	var delivered []int64
	// Track aggregates whose ordering is broken by a failure in this batch so we
	// preserve per-aggregate ordering: once an event for an aggregate fails, we
	// hold back its later events until the next poll.
	failedAggregates := make(map[string]struct{})

	for _, e := range batch {
		if ctx.Err() != nil {
			return len(delivered), ctx.Err()
		}
		key := e.AggregateType + "\x00" + e.AggregateID
		if _, blocked := failedAggregates[key]; blocked {
			continue
		}
		if err := r.dispatch(ctx, e); err != nil {
			failedAggregates[key] = struct{}{}
			r.recordFailed(e.EventType)
			r.logger.Warn("event delivery failed; will retry",
				slog.String("event_id", e.EventID),
				slog.String("event_type", e.EventType),
				slog.Any("error", err))
			if attempts, rerr := r.store.RecordFailure(ctx, e.ID); rerr != nil {
				r.logger.Error("record failure", slog.Int64("id", e.ID), slog.Any("error", rerr))
			} else if attempts >= failureThreshold {
				r.logger.Warn("event delivery threshold exceeded; possible poison message",
					slog.String("event_id", e.EventID),
					slog.Int64("outbox_id", e.ID),
					slog.Int("attempts", attempts))
			}
			continue
		}
		r.recordDelivered(e.EventType)
		delivered = append(delivered, e.ID)
	}

	if len(delivered) > 0 {
		if err := r.store.MarkDelivered(ctx, delivered); err != nil {
			return 0, fmt.Errorf("mark delivered: %w", err)
		}
	}
	return len(delivered), nil
}

// dispatch invokes every handler for the event. It is all-or-nothing: if any
// handler fails the event stays undelivered and is retried in full (handlers are
// idempotent, so re-invoking a succeeded handler is safe).
func (r *Relay) dispatch(ctx context.Context, e Event) error {
	handlers := r.handlersFor(e.EventType)
	for _, h := range handlers {
		if err := h(ctx, e); err != nil {
			return fmt.Errorf("handler for %q: %w", e.EventType, err)
		}
	}
	return nil
}
