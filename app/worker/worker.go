// Package worker is the background job entrypoint (`codeatlas worker`). It runs
// the transactional outbox relay (ADR-0011) that delivers cross-context domain
// events to in-process subscribers. Ingestion job processing is added by later
// cards; this card establishes the relay lifecycle and graceful shutdown.
package worker

import (
	"context"
	"errors"
	"log/slog"

	"github.com/adverax/codeatlas/internal/observability/metrics"
	"github.com/adverax/codeatlas/internal/platform/config"
	"github.com/adverax/codeatlas/internal/platform/events"
	"github.com/adverax/codeatlas/internal/platform/postgres"
	"github.com/adverax/codeatlas/internal/platform/redisclient"
)

// Run starts the worker and blocks until ctx is cancelled. It owns its
// PostgreSQL pool and Redis client and releases both on shutdown.
func Run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	pool, err := postgres.Connect(ctx, cfg.DB)
	if err != nil {
		return err
	}
	defer pool.Close()

	rdb, err := redisclient.Connect(ctx, cfg.Redis)
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()

	relay := events.NewRelay(
		events.NewPgStore(pool),
		cfg.Relay.PollInterval,
		cfg.Relay.BatchSize,
		logger,
	)
	// Instrument relay delivery outcomes (NFR-009). The metrics registry lives in
	// the worker process; exposing it over HTTP is the server's responsibility.
	relay.UseMetrics(metrics.NewPlatform(metrics.NewRegistry()))
	registerSubscribers(relay, logger)

	logger.Info("worker started")
	err = relay.Run(ctx)
	if errors.Is(err, context.Canceled) {
		logger.Info("worker stopped cleanly")
		return nil
	}
	return err
}

// registerSubscribers wires context event handlers onto the relay. Later cards
// register their real subscribers here (or via a registration hook). For the
// foundation card a single observability wildcard subscriber demonstrates the
// CTX-006 telemetry fan-out path (ADR-0011) and gives the relay something to do.
func registerSubscribers(relay *events.Relay, logger *slog.Logger) {
	relay.Subscribe("*", func(_ context.Context, e events.Event) error {
		logger.Debug("event observed",
			slog.String("event_id", e.EventID),
			slog.String("event_type", e.EventType),
			slog.String("aggregate", e.AggregateType+"/"+e.AggregateID))
		return nil
	})
}
