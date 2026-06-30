// Package worker is the background job entrypoint (`codeatlas worker`). It runs
// the transactional outbox relay (ADR-0011) that delivers cross-context domain
// events to in-process subscribers, the CTX-002 ingestion event consumer
// (POL-001/POL-002), and a pool of competing-consumer ingestion workers
// (ADR-0015) that claim IngestionJobs from Redis and run the pipeline.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/clone"
	"github.com/adverax/codeatlas/internal/ingestion/embed"
	"github.com/adverax/codeatlas/internal/ingestion/index"
	"github.com/adverax/codeatlas/internal/ingestion/job"
	"github.com/adverax/codeatlas/internal/ingestion/jobpg"
	"github.com/adverax/codeatlas/internal/ingestion/parse"
	"github.com/adverax/codeatlas/internal/ingestion/queue"
	chunkstore "github.com/adverax/codeatlas/internal/ingestion/store"
	"github.com/adverax/codeatlas/internal/observability/collector"
	"github.com/adverax/codeatlas/internal/observability/metrics"
	"github.com/adverax/codeatlas/internal/platform/config"
	"github.com/adverax/codeatlas/internal/platform/credentials"
	"github.com/adverax/codeatlas/internal/platform/events"
	"github.com/adverax/codeatlas/internal/platform/postgres"
	"github.com/adverax/codeatlas/internal/platform/redisclient"

	"github.com/jackc/pgx/v5/pgxpool"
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
	relay := events.NewRelay(
		events.NewPgStore(pool),
		cfg.Relay.PollInterval,
		cfg.Relay.BatchSize,
		logger,
	)
	// Instrument relay delivery outcomes (NFR-009). platMetrics is registered
	// on reg, which is exposed at /metrics via metricsSrv.
	relay.UseMetrics(platMetrics)

	// Wire the CTX-002 ingestion pipeline: queue, store, orchestrator, the event
	// consumer (POL-001/POL-002) registered on the relay, and the worker pool.
	col := collector.New(logger, reg)
	ingQueue := queue.New(rdb, queue.Options{})
	store := jobpg.New(pool)
	orch := buildOrchestrator(ctx, cfg, pool, store, col, logger)

	consumer := job.NewConsumer(store, ingQueue, store, nil, logger)
	consumer.Register(relay)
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

	// Launch the competing-consumer worker pool (ADR-0015, NFR-008). Each replica
	// claims jobs independently; one worker owns a job for its lifetime so its event
	// series is single-writer ordered. The pool runs WorkerPoolSize loops so ≥10
	// projects ingest concurrently. Pool utilisation + throughput are observed via a
	// shared poolMetrics registered on the same registry the /metrics endpoint serves.
	poolMetrics := newPoolMetrics(reg, cfg.WorkerPoolSize)
	var wg sync.WaitGroup
	host, _ := os.Hostname()
	for i := 0; i < cfg.WorkerPoolSize; i++ {
		w := job.NewWorker(fmt.Sprintf("%s-%d-%d", host, os.Getpid(), i), ingQueue, orch, 0, logger)
		w.SetMetrics(poolMetrics)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := w.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("ingestion worker exited", slog.Any("error", err))
			}
		}()
	}

	// Crash-recovery janitor (ADR-0015, NFR-008): periodically sweep the shared
	// processing structure for claims whose visibility deadline has lapsed and
	// re-queue them, independent of which (possibly hard-crashed) worker made the
	// claim. The interval is half the visibility window so an expired claim is
	// reclaimed promptly without hammering Redis.
	wg.Add(1)
	go func() {
		defer wg.Done()
		runJanitor(ctx, ingQueue, logger)
	}()

	logger.Info("worker started",
		slog.Int("ingestion_workers", cfg.WorkerPoolSize),
		slog.Int("file_concurrency", cfg.WorkerFileConcurrency),
		slog.Int("embedding_max_concurrency", cfg.Embedding.MaxConcurrency))
	relayErr := relay.Run(ctx)

	// Drain the worker pool (ctx is already cancelled when relay.Run returns).
	wg.Wait()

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

// runJanitor periodically reclaims lapsed in-flight claims until ctx is
// cancelled (ADR-0015 visibility-timeout recovery). It is the single global sweep
// that makes crash recovery independent of any ephemeral worker id.
func runJanitor(ctx context.Context, q *queue.RedisQueue, logger *slog.Logger) {
	interval := q.Visibility() / 2
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Bound the sweep: WithoutCancel keeps the janitor reclaiming during a
			// drain (ctx already cancelled), but WithTimeout caps it so an
			// unresponsive Redis at shutdown cannot block wg.Wait() forever.
			reclaimCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			n, err := q.ReclaimExpired(reclaimCtx, time.Now())
			cancel()
			if err != nil {
				logger.Warn("janitor reclaim failed", slog.Any("error", err))
			} else if n > 0 {
				logger.Info("janitor reclaimed lapsed jobs", slog.Int("count", n))
			}
		}
	}
}

// buildOrchestrator assembles the ingestion pipeline collaborators. The
// credential resolver is the platform seam that maps token_ref → decrypted PAT
// (internal/platform/credentials); when no encryption key is configured a
// resolver that fails closed is used so a private clone errors clearly rather
// than leaking or silently succeeding.
func buildOrchestrator(_ context.Context, cfg config.Config, pool *pgxpool.Pool, store *jobpg.Store, col *collector.Collector, logger *slog.Logger) *job.Orchestrator {
	var resolver job.CredentialResolver
	if cfg.ProjectsEncryptionKey != "" {
		if dec, err := credentials.NewAESGCMDecrypterFromHex(cfg.ProjectsEncryptionKey); err != nil {
			logger.Error("invalid projects encryption key; private clones will fail", slog.Any("error", err))
			resolver = failClosedResolver{}
		} else {
			resolver = credentials.NewPgResolver(pool, dec)
		}
	} else {
		logger.Warn("CODEATLAS_PROJECTS_ENCRYPTION_KEY unset; private repository clones will fail")
		resolver = failClosedResolver{}
	}

	// The chunk store is shared by the indexer (chunk persistence + embedding reuse,
	// CARD-005) AND by the orchestrator as the incremental-reindex/retention surface
	// (FR-014, CMD-014). One instance keeps both over the same pool.
	chunks := chunkstore.New(pool)

	// Wrap the live git cloner with the OPTIONAL EXT-005 clone-archive cache
	// (COMP-015, ADR-0018). When CloneCacheDir is unset the wrapper is a transparent
	// pass-through, so EXT-005's absence is tolerated (CON-004).
	var cloner clone.Cloner = clone.NewGitCloner(clone.Options{Timeout: 10 * time.Minute})
	if cfg.CloneCacheDir != "" {
		cloner = clone.NewCachingCloner(cloner, clone.NewFSArchiveCache(cfg.CloneCacheDir))
		logger.Info("EXT-005 clone-archive cache enabled", slog.String("dir", cfg.CloneCacheDir))
	}

	return job.NewOrchestrator(job.Deps{
		Store:             store,
		Cloner:            cloner,
		Credentials:       resolver,
		Exclusions:        store,
		Connections:       store,
		Indexer:           buildIndexer(cfg, chunks, logger),
		Snapshots:         store,
		Reindex:           chunks,
		Observer:          col,
		Logger:            logger,
		FileConcurrency:   cfg.WorkerFileConcurrency,
		SnapshotRetention: cfg.SnapshotRetention,
	})
}

// buildIndexer assembles the real chunk→embed→store pipeline (CARD-005) that fills
// the Indexer seam. The embedding provider is the EXT-003 REST adapter when an
// endpoint is configured; otherwise a deterministic local embedder is used so the
// pipeline runs end to end in development without an external API.
func buildIndexer(cfg config.Config, chunks *chunkstore.Store, logger *slog.Logger) job.Indexer {
	var provider embed.Provider
	if cfg.Embedding.Endpoint != "" {
		rest, err := embed.NewRESTProvider(embed.RESTOptions{
			Endpoint: cfg.Embedding.Endpoint,
			APIKey:   cfg.Embedding.APIKey,
			Model:    cfg.Embedding.Model,
			Timeout:  cfg.Embedding.CallTimeout,
		})
		if err != nil {
			logger.Error("invalid embedding provider config; using local embedder", slog.Any("error", err))
			provider = embed.NewHashEmbedder()
		} else {
			provider = rest
		}
	} else {
		logger.Warn("CODEATLAS_EMBEDDING_ENDPOINT unset; using deterministic local embedder (not for production retrieval)")
		provider = embed.NewHashEmbedder()
	}

	// A single process-wide Generator is shared by every worker and every file, so
	// one CallLimiter sized by Embedding.MaxConcurrency caps the TOTAL concurrent
	// EXT-003 calls across the whole pool regardless of intra-job/inter-job
	// parallelism (ADR-0015 provider rate-limit safety). MaxConcurrency <= 0 → no cap.
	generator := embed.NewGenerator(provider, chunks, embed.Options{
		BatchSize:   cfg.Embedding.BatchSize,
		Concurrency: cfg.Embedding.Concurrency,
		CallTimeout: cfg.Embedding.CallTimeout,
		MaxRetries:  cfg.Embedding.MaxRetries,
		Limiter:     embed.NewSemaphore(cfg.Embedding.MaxConcurrency),
	})
	return index.New(parse.New(parse.Options{}), generator, chunks)
}

// failClosedResolver is used when no encryption key is configured: every resolve
// fails so a private clone surfaces a clear error instead of leaking or hanging.
type failClosedResolver struct{}

func (failClosedResolver) Resolve(context.Context, string) (string, error) {
	return "", errors.New("worker: no credential resolver configured (CODEATLAS_PROJECTS_ENCRYPTION_KEY unset)")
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
