// Package worker is the background job entrypoint (`codeatlas worker`). It runs
// the transactional outbox relay (ADR-0011) that delivers cross-context domain
// events to in-process subscribers. Ingestion job processing is added by later
// cards; this card establishes the relay lifecycle and graceful shutdown.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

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

	// Pre-bind the metrics port before starting the relay so that a port
	// conflict is detected immediately and Run returns an error rather than
	// silently running without a scrapable /metrics endpoint (NFR-009).
	// The address is configurable via CODEATLAS_WORKER_METRICS_ADDR (default :9091).
	reg, platMetrics, metricsSrv, metricsLn, err := buildMetricsServer(cfg.WorkerMetricsAddr)
	if err != nil {
		return err
	}
	// reg is stored on the server's handler; keep the reference alive via the
	// returned platMetrics and relay wiring below.
	_ = reg

	relay := events.NewRelay(
		events.NewPgStore(pool),
		cfg.Relay.PollInterval,
		cfg.Relay.BatchSize,
		logger,
	)
	// Instrument relay delivery outcomes (NFR-009). platMetrics is registered
	// on reg, which is exposed at /metrics via metricsSrv.
	relay.UseMetrics(platMetrics)
	registerSubscribers(relay, logger)

	// Start the metrics server. Since we already hold the listener the only
	// errors from Serve are operational (connection resets etc.) rather than
	// startup failures, so we log them but do not abort the relay.
	go func() {
		logger.Info("worker metrics listening", slog.String("addr", metricsLn.Addr().String()))
		if err := metricsSrv.Serve(metricsLn); !errors.Is(err, http.ErrServerClosed) && err != nil {
			logger.Error("worker metrics server error", slog.Any("error", err))
		}
	}()

	logger.Info("worker started")
	relayErr := relay.Run(ctx)

	// Gracefully stop the metrics server alongside the relay.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = metricsSrv.Shutdown(shutdownCtx)

	if errors.Is(relayErr, context.Canceled) {
		logger.Info("worker stopped cleanly")
		return nil
	}
	return relayErr
}

// buildMetricsServer pre-binds addr and returns the registry, Platform, HTTP
// server, and live listener. A bind error is returned immediately so callers
// can fail fast rather than silently running without metrics (NFR-009).
// The caller must call metricsSrv.Shutdown (or Close) to release the listener.
func buildMetricsServer(addr string) (*metrics.Registry, *metrics.Platform, *http.Server, net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	reg := metrics.NewRegistry()
	plat := metrics.NewPlatform(reg)

	mux := http.NewServeMux()
	mux.Handle("/metrics", reg.Handler())
	srv := &http.Server{
		Handler:           mux,
		ReadTimeout:       5 * time.Second,
		ReadHeaderTimeout: 2 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return reg, plat, srv, ln, nil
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
