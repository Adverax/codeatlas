// Package server is the HTTP API entrypoint (`codeatlas serve`). This foundation
// card only exposes liveness and readiness probes; feature endpoints are added
// by later cards, OpenAPI-first. It owns its PostgreSQL pool and Redis client and
// shuts both down gracefully.
package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	agentmemoryapi "github.com/adverax/codeatlas/internal/agentmemory/api"
	agentmemoryservice "github.com/adverax/codeatlas/internal/agentmemory/service"
	agentmemorystore "github.com/adverax/codeatlas/internal/agentmemory/store"
	"github.com/adverax/codeatlas/internal/observability/collector"
	"github.com/adverax/codeatlas/internal/observability/metrics"
	"github.com/adverax/codeatlas/internal/platform/auth"
	"github.com/adverax/codeatlas/internal/platform/config"
	"github.com/adverax/codeatlas/internal/platform/postgres"
	"github.com/adverax/codeatlas/internal/platform/redisclient"
	projectmanagement "github.com/adverax/codeatlas/internal/projectmanagement"
	pmconfig "github.com/adverax/codeatlas/internal/projectmanagement/config"
	"github.com/adverax/codeatlas/internal/projectmanagement/githost"
	"github.com/adverax/codeatlas/internal/projectmanagement/httpapi"
	pmrepo "github.com/adverax/codeatlas/internal/projectmanagement/repository"
	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	retrievalembed "github.com/adverax/codeatlas/internal/retrieval/embed"
	"github.com/adverax/codeatlas/internal/retrieval/generation"
	retrievalhttp "github.com/adverax/codeatlas/internal/retrieval/httpapi"
	"github.com/adverax/codeatlas/internal/retrieval/query"
	"github.com/adverax/codeatlas/internal/retrieval/rerank"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// Run starts the HTTP server and blocks until ctx is cancelled (e.g. SIGINT /
// SIGTERM) or the listener fails. On cancellation it flips readiness to unhealthy
// and drains in-flight requests within cfg.HTTP.ShutdownTimeout.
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

	var ready atomic.Bool
	ready.Store(true)

	// Observability exposer (COMP-031, ADR-0009): a process-wide metrics registry
	// scraped at /metrics. Foundation emit points (HTTP requests, panic recovery)
	// are instrumented via platMetrics.
	reg := metrics.NewRegistry()
	platMetrics := metrics.NewPlatform(reg)

	mux := http.NewServeMux()
	mux.Handle("/metrics", reg.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeStatus(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() {
			writeStatus(w, http.StatusServiceUnavailable, "shutting_down")
			return
		}
		if err := postgres.Healthcheck(r.Context(), pool, cfg.DB.QueryTimeout); err != nil {
			logger.Warn("readiness: postgres unhealthy", slog.Any("error", err))
			writeStatus(w, http.StatusServiceUnavailable, "db_unavailable")
			return
		}
		if err := redisclient.Healthcheck(r.Context(), rdb, cfg.Redis.ReadTimeout); err != nil {
			logger.Warn("readiness: redis unhealthy", slog.Any("error", err))
			writeStatus(w, http.StatusServiceUnavailable, "redis_unavailable")
			return
		}
		writeStatus(w, http.StatusOK, "ready")
	})

	// Protected feature routes (added by later cards, OpenAPI-first) live behind
	// the JWT gateway (ADR-0012). Health/readiness probes stay public above. The
	// subtree is mounted only when auth key material is configured; the gateway
	// authenticates every request reaching it and injects the verified principal.
	if auth.Configured(cfg.Auth) {
		verifier, err := auth.VerifierFromConfig(cfg.Auth)
		if err != nil {
			return err
		}
		protected := http.NewServeMux()
		mux.Handle("/api/", auth.Gateway(verifier, logger)(protected))
		logger.Info("auth gateway enabled",
			slog.String("signing_method", cfg.Auth.SigningMethod))

		// CTX-001 Project Management endpoints (FR-001/FR-002/FR-020), mounted on
		// the auth-gated /api/ subtree. The PAT cipher is built from the configured
		// encryption key; when absent a null cipher disables repository connection
		// (connect returns 503 encryption_unavailable) while the other endpoints still operate.
		var cipher pmrepo.Cipher = pmrepo.UnavailableCipher{}
		if cfg.ProjectsEncryptionKey != "" {
			c, cerr := pmrepo.NewAESGCMCipherFromHex(cfg.ProjectsEncryptionKey)
			if cerr != nil {
				return cerr
			}
			cipher = c
		} else {
			logger.Warn("projects: no encryption key configured; repository connection disabled")
		}
		pmRepo := projectmanagement.NewPgRepository(pool)
		pmSvc := projectmanagement.NewService(
			pmRepo,
			githost.NewGitHub(),
			cipher,
			logger,
		)
		httpapi.Mount(protected, pmSvc)

		// CTX-003 Retrieval & Generation endpoints (FR-013/FR-023/NFR-003) on the
		// auth-gated /api/ subtree. The retrieval read path reads chunks/embeddings
		// directly from the shared schema (ADR-0007) and embeds the query via
		// EXT-003 (REST adapter when configured, else a deterministic local
		// embedder matching the dev ingestion path). Telemetry flows through the
		// shared collector (COMP-030, ADR-0009).
		retrievalSvc, rerr := buildRetrievalService(cfg, pool, logger, reg, pmRepo)
		if rerr != nil {
			return rerr
		}
		retrievalhttp.Mount(protected, retrievalSvc)

		// CTX-004 Agent Memory (FR-022, INV-011/INV-012). Construct the pgx-backed
		// store and the agent-memory Service at the composition root so the bounded
		// context is LIVE with the real pool (not dead code). The same store also
		// implements api.RetrievalPort (QueryMemories) — exposed here so CTX-003 can
		// prepend a project's confirmed "Known facts" before context assembly.
		//
		// Remaining cross-context wiring is a deliberate follow-up (see CARD-014
		// notes), because it depends on CTX-003/CTX-002 integration points that do
		// not exist yet:
		//   - the agent-loop store-trigger: when CTX-003 (CTX-003 query loop) decides
		//     a confirmed fact should persist, it calls agentMemSvc.StoreAgentMemory;
		//   - the prune hook: when CTX-002 snapshot retention prunes chunks, it calls
		//     agentMemStore.MarkCitationsStale to mark dependent citations stale;
		//   - prepending agentMemRetrieval results as "Known facts" in CTX-003
		//     context assembly.
		agentMemStore := agentmemorystore.New(pool)
		agentMemSvc := agentmemoryservice.New(agentMemStore, agentMemStore, agentmemoryservice.WithLogger(logger))
		var agentMemRetrieval agentmemoryapi.RetrievalPort = agentMemStore
		logger.Info("agent memory context live (CTX-004)",
			slog.Bool("store_ready", agentMemSvc != nil),
			slog.Bool("retrieval_port_ready", agentMemRetrieval != nil))
	} else {
		logger.Warn("auth gateway disabled: no signing key configured; protected routes are not mounted")
	}

	srv := &http.Server{
		Addr:              cfg.HTTP.Addr,
		Handler:           recoverMiddleware(logger, platMetrics, metricsMiddleware(platMetrics, mux)),
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
		// BaseContext must be decoupled from the shutdown signal context so that
		// in-flight request contexts are NOT cancelled the instant srv.Shutdown
		// starts draining.  The drain timeout is owned by shutdownCtx below.
		BaseContext: func(net.Listener) context.Context { return context.Background() },
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("http server listening", slog.String("addr", cfg.HTTP.Addr))
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		logger.Info("shutdown signal received; draining http server")
		ready.Store(false)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.HTTP.ShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	}
}

// buildRetrievalService assembles the CTX-003 retrieval read path: the
// query-embedding client (EXT-003), the pgvector ANN read model over the shared
// schema (ADR-0007), the context assembler (FR-013), and the Query & Conversation
// Service (COMP-017, FR-023). The conversation context is kept in-process
// (sliding window); a Redis-backed store can replace it without touching callers.
func buildRetrievalService(cfg config.Config, pool *pgxpool.Pool, logger *slog.Logger, reg *metrics.Registry, pmRepo *projectmanagement.PgRepository) (*query.Service, error) {
	var embedder retrievalembed.Client
	if cfg.Embedding.Endpoint != "" {
		rest, err := retrievalembed.NewRESTClient(retrievalembed.RESTOptions{
			Endpoint: cfg.Embedding.Endpoint,
			APIKey:   cfg.Embedding.APIKey,
			Model:    cfg.Embedding.Model,
			Timeout:  cfg.Embedding.CallTimeout,
		})
		if err != nil {
			return nil, err
		}
		embedder = rest
	} else {
		logger.Warn("CODEATLAS_EMBEDDING_ENDPOINT unset; query embedding uses the deterministic local embedder (not for production retrieval)")
		embedder = retrievalembed.NewHashClient()
	}

	engine, err := search.NewEngine(embedder, search.NewPgVectorStore(pool, search.WithLogger(logger)), search.Options{
		Timeout: cfg.DB.QueryTimeout,
		Hybrid: search.HybridConfig{
			VectorWeight:           cfg.Search.HybridVectorWeight,
			IdentifierVectorWeight: cfg.Search.HybridIdentifierVectorWeight,
		},
	})
	if err != nil {
		return nil, err
	}

	assembler := assembly.New(assembly.Options{})
	col := collector.New(logger, reg)

	// CARD-009 reranker (COMP-019, EXT-004). When no endpoint is configured the
	// reranker is left nil and retrieval returns the raw FR-011 hybrid order
	// (ADR-0004 optional_with_fallback; AC-035). When configured, the Stage wraps
	// the REST adapter with the NFR-004 budget, the FR-012 candidate cap, and the
	// collector Observer so reranking_latency is emitted on success.
	rerankStage, rerr := buildRerankerStage(cfg.Reranker, col, logger)
	if rerr != nil {
		return nil, rerr
	}
	var rerankOpt query.Reranker
	if rerankStage != nil {
		rerankOpt = rerankStage
	} else {
		logger.Warn("CODEATLAS_RERANKER_ENDPOINT unset; reranking disabled (raw hybrid order)")
	}

	// CARD-007 answer generator (COMP-021, EXT-002). When no LLM endpoint is
	// configured the generator is left nil and the service returns only the
	// assembled context (development without an external LLM). When configured, the
	// generator owns the EXT-002 anti-corruption layer: LLM data-policy enforcement
	// (deny/mask, ADR-0017) resolved over the CTX-001 project store, citation
	// enforcement (INV-009), and the insufficient-evidence path (INV-010).
	var gen query.Generator
	if cfg.LLM.Endpoint != "" {
		provider, perr := generation.NewRESTProvider(generation.RESTOptions{
			Endpoint:   cfg.LLM.Endpoint,
			APIKey:     cfg.LLM.APIKey,
			Model:      cfg.LLM.Model,
			Timeout:    cfg.LLM.CallTimeout,
			MaxRetries: cfg.LLM.MaxRetries,
		})
		if perr != nil {
			return nil, perr
		}
		g, gerr := generation.New(
			provider,
			policyAdapter{repo: pmRepo},
			nil, // shared platform masker (ADR-0017)
			collectorTelemetry{col: col},
			generation.Options{
				Model:       cfg.LLM.Model,
				MaxTokens:   cfg.LLM.MaxTokens,
				Temperature: cfg.LLM.Temperature,
				Budget:      cfg.LLM.AnswerBudget,
			},
		)
		if gerr != nil {
			return nil, gerr
		}
		gen = g
	} else {
		logger.Warn("CODEATLAS_LLM_ENDPOINT unset; answer generation disabled (retrieval returns assembled context only)")
	}

	return query.NewService(
		query.NewMemoryStore(0),
		engine,
		assembler,
		col,
		gen,
		query.Options{
			// NFR-002: bound the whole answer path (retrieve+assemble+generate) by the
			// configured answer budget, set once at the SubmitQuestion entry.
			AnswerBudget: cfg.LLM.AnswerBudget,
			// CARD-009: optional reranking stage (nil when endpoint is empty).
			Reranker: rerankOpt,
		},
	)
}

// llmPolicyReader is the minimal CTX-001 read port the policy adapter needs: the
// stored per-project LLM data policy (FR-020). *projectmanagement.PgRepository
// satisfies it. Depending on this narrow port (rather than the concrete repository)
// keeps the storage -> enforcement link testable without a database.
type llmPolicyReader interface {
	GetLLMDataPolicy(ctx context.Context, projectID string) (pmconfig.LLMDataPolicy, error)
}

// buildRerankerStage constructs the CARD-009 optional reranking stage when
// cfg.Endpoint is non-empty, mirroring the endpoint-gated LLM/embedding pattern.
// Returns nil when reranking is disabled (empty endpoint); the caller must treat a
// nil return as a disabled reranker and pass nil to query.Options.Reranker to keep
// the interface nil (not a typed-nil interface which would bypass the nil check).
func buildRerankerStage(cfg config.RerankerConfig, obs rerank.Observer, log *slog.Logger) (*rerank.Stage, error) {
	if cfg.Endpoint == "" {
		return nil, nil
	}
	rr, err := rerank.NewRESTReranker(rerank.RESTOptions{
		Endpoint:   cfg.Endpoint,
		APIKey:     cfg.APIKey,
		Model:      cfg.Model,
		Timeout:    cfg.CallTimeout,
		MaxRetries: cfg.MaxRetries,
	})
	if err != nil {
		return nil, err
	}
	return rerank.NewStage(rr, obs, log, rerank.Options{
		Budget:        cfg.Budget,
		MaxCandidates: cfg.MaxCandidates,
	}), nil
}

// policyAdapter resolves the CTX-001 per-project LLM data policy (FR-020) into the
// generation context's policy enum, without the generation package importing CTX-001
// (NFR-007). A read error or an unknown value fails closed to deny.
type policyAdapter struct {
	repo llmPolicyReader
}

func (a policyAdapter) LLMDataPolicy(ctx context.Context, projectID string) (generation.DataPolicy, error) {
	p, err := a.repo.GetLLMDataPolicy(ctx, projectID)
	if err != nil {
		return generation.PolicyDeny, err
	}
	switch p {
	case pmconfig.PolicyAllowExternalLLM:
		return generation.PolicyAllow, nil
	case pmconfig.PolicyMaskSensitiveData:
		return generation.PolicyMask, nil
	case pmconfig.PolicyDenyExternalLLM:
		return generation.PolicyDeny, nil
	default:
		// Unknown/unset value fails closed: do not send data to EXT-002.
		return generation.PolicyDeny, nil
	}
}

// collectorTelemetry adapts the shared observability collector to the generation
// Telemetry port (primitive-typed) so generation need not import the observability
// library directly.
type collectorTelemetry struct {
	col *collector.Collector
}

func (t collectorTelemetry) LLMCall(ctx context.Context, projectID, model string, maxTokens int, temperature float64, promptChars int) {
	t.col.LLMCall(ctx, projectID, collector.LLMParams{
		Model:       model,
		MaxTokens:   maxTokens,
		Temperature: temperature,
		PromptChars: promptChars,
	})
}

func (t collectorTelemetry) AnswerGenerated(ctx context.Context, projectID, questionID, model string, llmLatency, answerLatency time.Duration, tokenCount int, costUSD float64) {
	t.col.AnswerGenerated(ctx, projectID, collector.AnswerResult{
		QuestionID:    questionID,
		Model:         model,
		LLMLatency:    llmLatency,
		AnswerLatency: answerLatency,
		TokenCount:    tokenCount,
		CostUSD:       costUSD,
	})
}

func writeStatus(w http.ResponseWriter, code int, status string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(`{"status":"` + status + `"}`))
}

// routePattern returns the matched ServeMux route pattern for a request
// (available from Go 1.22 via r.Pattern). Falls back to "unmatched" when the
// mux has not yet set the pattern (e.g. for 404 responses or when called
// before mux dispatch). Using the pattern instead of r.URL.Path prevents
// unbounded cardinality on the metric label (NFR-009).
func routePattern(r *http.Request) string {
	if p := r.Pattern; p != "" {
		return p
	}
	return "unmatched"
}

// recoverMiddleware catches panics in any handler, logs them, increments the
// panics_recovered_total metric (NFR-009), and returns 500 so a single bad
// request never crashes the process (forge:engineering-standards §3).
//
// The panic label uses the matched route pattern (set by ServeMux before the
// handler is called) rather than r.URL.Path to avoid unbounded cardinality.
func recoverMiddleware(logger *slog.Logger, m *metrics.Platform, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				pattern := routePattern(r)
				m.PanicRecovered(pattern)
				logger.Error("panic recovered",
					slog.Any("panic", rec),
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.String("route", pattern))
				writeStatus(w, http.StatusInternalServerError, "internal_error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// metricsMiddleware records request counts and latency for every HTTP request
// that returns normally (NFR-009). Panicking requests unwind to
// recoverMiddleware and are accounted for by panics_recovered_total instead.
//
// The path label uses the matched route pattern rather than r.URL.Path to
// avoid unbounded metric cardinality (e.g. /users/123 → /users/{id}).
func metricsMiddleware(m *metrics.Platform, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		// r.Pattern is set by ServeMux.ServeHTTP before dispatching to the
		// handler, so it is available here after next.ServeHTTP returns.
		m.ObserveHTTP(r.Method, routePattern(r), sw.status, time.Since(start).Seconds())
	})
}

// statusRecorder captures the response status code for request metrics.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.wroteHeader = true
	}
	return s.ResponseWriter.Write(b)
}
