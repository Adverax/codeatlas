// Package config loads codeatlas runtime configuration from environment
// variables, with an optional YAML file as a base layer. Environment variables
// always take precedence over file values so that the Docker Compose / Makefile
// environment (CODEATLAS_DB_DSN, CODEATLAS_REDIS_URL, ...) remains the source of
// truth for local development and deployment.
//
// Every timeout and pool-size value is validated to be strictly positive at load
// time: a zero timeout means "wait forever" and is a production hazard
// (forge:engineering-standards §3).
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the fully-resolved runtime configuration shared by the server,
// worker, and migrate entrypoints.
type Config struct {
	// LogLevel is one of debug, info, warn, error.
	LogLevel string `yaml:"log_level"`

	HTTP      HTTPConfig      `yaml:"http"`
	DB        DBConfig        `yaml:"db"`
	Redis     RedisConfig     `yaml:"redis"`
	Relay     RelayConfig     `yaml:"relay"`
	Auth      AuthConfig      `yaml:"auth"`
	Embedding EmbeddingConfig `yaml:"embedding"`
	Search    SearchConfig    `yaml:"search"`
	Reranker  RerankerConfig  `yaml:"reranker"`
	LLM       LLMConfig       `yaml:"llm"`
	// WorkerPoolSize bounds the number of concurrent worker loops in the pool
	// (NFR-008): how many IngestionJobs run concurrently across the process.
	WorkerPoolSize int `yaml:"worker_pool_size"`
	// WorkerFileConcurrency bounds intra-job parallelism (NFR-001, ADR-0015): how
	// many files of a SINGLE IngestionJob are chunk→embed→stored concurrently.
	// Total concurrent provider calls remain capped by Embedding.MaxConcurrency.
	WorkerFileConcurrency int `yaml:"worker_file_concurrency"`
	// WorkerMetricsAddr is the TCP address the worker process listens on for
	// Prometheus scrapes. It is separate from the main HTTP server so each
	// process can be scraped independently (NFR-009).
	WorkerMetricsAddr string `yaml:"worker_metrics_addr"`
	// SnapshotRetention is the bounded number of snapshots kept per project
	// (ADR-0018): the active snapshot plus SnapshotRetention-1 prior ones. Older
	// snapshots are pruned by CMD-014, removing the chunks they orphan. Must be >= 1.
	SnapshotRetention int `yaml:"snapshot_retention"`
	// CloneCacheDir is the OPTIONAL local directory backing the EXT-005 clone-archive
	// cache (COMP-015, ADR-0018). When empty the cache is disabled and every reindex
	// clones live — EXT-005 is optional and its absence is tolerated (CON-004).
	CloneCacheDir string `yaml:"clone_cache_dir"`
	// ProjectsEncryptionKey is the hex-encoded 32-byte (64 hex chars) AES-256 key
	// used to encrypt repository PATs at rest (CTX-001, FR-001/NFR-005). Optional:
	// when empty, repository connection is disabled and other endpoints still run.
	// Read from CODEATLAS_PROJECTS_ENCRYPTION_KEY; never logged.
	ProjectsEncryptionKey string `yaml:"projects_encryption_key"`
}

// HTTPConfig configures the health/readiness HTTP server. Feature endpoints are
// added by later cards; this card only stands up health checks.
type HTTPConfig struct {
	Addr              string        `yaml:"addr"`
	ReadTimeout       time.Duration `yaml:"read_timeout"`
	ReadHeaderTimeout time.Duration `yaml:"read_header_timeout"`
	WriteTimeout      time.Duration `yaml:"write_timeout"`
	IdleTimeout       time.Duration `yaml:"idle_timeout"`
	ShutdownTimeout   time.Duration `yaml:"shutdown_timeout"`
}

// DBConfig configures the shared PostgreSQL + pgvector connection pool.
type DBConfig struct {
	DSN            string        `yaml:"dsn"`
	MaxConns       int           `yaml:"max_conns"`
	MinConns       int           `yaml:"min_conns"`
	ConnectTimeout time.Duration `yaml:"connect_timeout"`
	// QueryTimeout is the default per-query deadline applied via context where a
	// caller does not supply a tighter one.
	QueryTimeout time.Duration `yaml:"query_timeout"`
}

// RedisConfig configures the Redis client used for the ingestion job queue,
// cache, and rate limiting.
type RedisConfig struct {
	URL          string        `yaml:"url"`
	DialTimeout  time.Duration `yaml:"dial_timeout"`
	ReadTimeout  time.Duration `yaml:"read_timeout"`
	WriteTimeout time.Duration `yaml:"write_timeout"`
	PoolSize     int           `yaml:"pool_size"`
}

// RelayConfig configures the transactional outbox relay (ADR-0011).
type RelayConfig struct {
	PollInterval time.Duration `yaml:"poll_interval"`
	BatchSize    int           `yaml:"batch_size"`
}

// AuthConfig configures the JWT gateway (ADR-0012). When neither Secret (HS256)
// nor PublicKeyPEM (RS256) is supplied, authentication is unconfigured and the
// server runs in health-only mode — no protected routes are mounted. Secrets and
// keys are read from the environment and are never logged.
type AuthConfig struct {
	// SigningMethod is HS256 or RS256 (RS256 preferred for production so the
	// verifier need not hold signing capability).
	SigningMethod string `yaml:"signing_method"`
	// Secret is the HMAC shared secret for HS256.
	Secret string `yaml:"secret"`
	// PrivateKeyPEM signs tokens for RS256 (issuer side).
	PrivateKeyPEM string `yaml:"private_key_pem"`
	// PublicKeyPEM verifies tokens for RS256 (gateway side).
	PublicKeyPEM string `yaml:"public_key_pem"`
	// Issuer is stamped on issued tokens and required to match on verification.
	Issuer string `yaml:"issuer"`
	// TokenTTL is the lifetime of issued tokens.
	TokenTTL time.Duration `yaml:"token_ttl"`
	// ClockSkew is the leeway allowed when checking token expiry.
	ClockSkew time.Duration `yaml:"clock_skew"`
}

// EmbeddingConfig configures the EXT-003 embedding-model adapter (COMP-013).
// When Endpoint is empty the worker falls back to a deterministic local embedder
// so the chunk→embed→store pipeline runs without an external API in development;
// production sets Endpoint, Model and APIKey. The APIKey is read from the
// environment and is never logged.
type EmbeddingConfig struct {
	// Endpoint is the embeddings API URL. Empty disables the REST adapter and uses
	// the local hash embedder.
	Endpoint string `yaml:"endpoint"`
	// APIKey is the bearer token for the embeddings API (optional; never logged).
	APIKey string `yaml:"api_key"`
	// Model is the embedding model identifier.
	Model string `yaml:"model"`
	// BatchSize bounds how many chunk texts are sent per EXT-003 call.
	BatchSize int `yaml:"batch_size"`
	// Concurrency caps how many embedding batches run at once WITHIN a single
	// Generate call (one file).
	Concurrency int `yaml:"concurrency"`
	// MaxConcurrency is the GLOBAL ceiling on concurrent EXT-003 provider calls
	// across the whole process — all workers, all in-flight jobs, all files
	// (provider rate-limit safety, ADR-0015). A value <= 0 disables the global cap.
	MaxConcurrency int `yaml:"max_concurrency"`
	// CallTimeout bounds a single EXT-003 call.
	CallTimeout time.Duration `yaml:"call_timeout"`
	// MaxRetries is the number of additional attempts after a transient failure.
	MaxRetries int `yaml:"max_retries"`
}

// SearchConfig tunes the CTX-003 hybrid search scoring (FR-011, ADR-0013). The
// weights configure the α used as the RRF side weight (w_vec = α, w_kw = 1−α). Both
// must be in (0,1]; an out-of-range value is rejected by Validate (fail fast).
type SearchConfig struct {
	// HybridVectorWeight is the default α (vector weight) for natural-language
	// questions. Defaults to 0.6 (ADR-0013).
	HybridVectorWeight float64 `yaml:"hybrid_vector_weight"`
	// HybridIdentifierVectorWeight is α for exact-identifier queries; lower so the
	// keyword weight (1−α) exceeds the default 0.4 (AC-032). Defaults to 0.3.
	HybridIdentifierVectorWeight float64 `yaml:"hybrid_identifier_vector_weight"`
}

// RerankerConfig configures the EXT-004 reranker ACL (COMP-019, ADR-0004, FR-012).
// The reranker is OPTIONAL (ADR-0004 optional_with_fallback): when Endpoint is empty
// the reranking stage is disabled and retrieval returns the raw hybrid scores
// (FR-011); when EXT-004 is unreachable or exceeds Budget at runtime the pipeline
// degrades to the same raw order (AC-035). The APIKey is read from the environment
// and is never logged.
type RerankerConfig struct {
	// Endpoint is the rerank API URL. Empty disables reranking (the no-EXT-004
	// deployment of ADR-0004).
	Endpoint string `yaml:"endpoint"`
	// APIKey is the bearer token for the rerank API (optional; never logged).
	APIKey string `yaml:"api_key"`
	// Model is the reranker (cross-encoder) model identifier.
	Model string `yaml:"model"`
	// Budget is the hard wall-clock cap on a single reranking call (NFR-004 p95 ≤2s).
	// Exceeding it falls back to the raw hybrid order.
	Budget time.Duration `yaml:"budget"`
	// CallTimeout caps a single EXT-004 HTTP attempt.
	CallTimeout time.Duration `yaml:"call_timeout"`
	// MaxRetries is the number of additional attempts after a transient failure.
	MaxRetries int `yaml:"max_retries"`
	// MaxCandidates caps how many top candidates are sent to EXT-004 (FR-012: ≤50).
	MaxCandidates int `yaml:"max_candidates"`
}

// LLMConfig configures the EXT-002 answer-generation provider (COMP-021, CARD-007).
// When Endpoint is empty the answer generator is disabled and the retrieval read
// path returns only the assembled context (no LLM call) — so the service runs in
// development without an external LLM. Production sets Endpoint, Model and APIKey.
// The APIKey is read from the environment and is never logged.
type LLMConfig struct {
	// Endpoint is the chat-completions API URL. Empty disables answer generation.
	Endpoint string `yaml:"endpoint"`
	// APIKey is the bearer token for the LLM API (optional; never logged).
	APIKey string `yaml:"api_key"`
	// Model is the LLM model identifier.
	Model string `yaml:"model"`
	// MaxTokens bounds the generated completion length.
	MaxTokens int `yaml:"max_tokens"`
	// Temperature controls sampling (0 = deterministic/grounded).
	Temperature float64 `yaml:"temperature"`
	// CallTimeout caps a SINGLE EXT-002 attempt. The provider further bounds each
	// attempt to a fraction of the remaining AnswerBudget so retries fit the budget.
	CallTimeout time.Duration `yaml:"call_timeout"`
	// MaxRetries is the number of additional attempts after a transient failure.
	MaxRetries int `yaml:"max_retries"`
	// AnswerBudget bounds the WHOLE answer-generation path across all retries
	// (NFR-002 p95 <= 10s). The generator wraps the request context with this
	// deadline at its entrypoint, and the provider divides the remaining budget
	// across the attempts still to run so total wall-clock stays within it.
	AnswerBudget time.Duration `yaml:"answer_budget"`
}

// Default returns a Config populated with sensible production-safe defaults.
// DSN and Redis URL have no default and must be supplied via env or YAML.
func Default() Config {
	return Config{
		LogLevel: "info",
		HTTP: HTTPConfig{
			Addr:              ":8080",
			ReadTimeout:       15 * time.Second,
			ReadHeaderTimeout: 5 * time.Second,
			WriteTimeout:      15 * time.Second,
			IdleTimeout:       60 * time.Second,
			ShutdownTimeout:   15 * time.Second,
		},
		DB: DBConfig{
			MaxConns:       10,
			MinConns:       0,
			ConnectTimeout: 5 * time.Second,
			QueryTimeout:   30 * time.Second,
		},
		Redis: RedisConfig{
			DialTimeout:  5 * time.Second,
			ReadTimeout:  3 * time.Second,
			WriteTimeout: 3 * time.Second,
			PoolSize:     10,
		},
		Relay: RelayConfig{
			PollInterval: 500 * time.Millisecond,
			BatchSize:    100,
		},
		Auth: AuthConfig{
			SigningMethod: "HS256",
			Issuer:        "codeatlas",
			TokenTTL:      time.Hour,
			ClockSkew:     60 * time.Second,
		},
		Embedding: EmbeddingConfig{
			Model:          "text-embedding-3-small",
			BatchSize:      64,
			Concurrency:    4,
			MaxConcurrency: 8,
			CallTimeout:    30 * time.Second,
			MaxRetries:     3,
		},
		Search: SearchConfig{
			HybridVectorWeight:           0.6,
			HybridIdentifierVectorWeight: 0.3,
		},
		Reranker: RerankerConfig{
			Model:         "rerank-english-v3.0",
			Budget:        2 * time.Second,
			CallTimeout:   2 * time.Second,
			MaxRetries:    1,
			MaxCandidates: 50,
		},
		LLM: LLMConfig{
			Model:        "gpt-4o-mini",
			MaxTokens:    1024,
			Temperature:  0,
			CallTimeout:  10 * time.Second,
			MaxRetries:   2,
			AnswerBudget: 10 * time.Second,
		},
		WorkerPoolSize:        10,
		WorkerFileConcurrency: 8,
		WorkerMetricsAddr:     ":9091",
		SnapshotRetention:     3,
	}
}

// Getenv is the environment lookup used by Load. It is a variable so tests can
// inject a deterministic environment without mutating the process env.
type Getenv func(key string) string

// Load resolves configuration in three layers, lowest precedence first:
//  1. Default()
//  2. the YAML file at $CODEATLAS_CONFIG (if set and non-empty)
//  3. environment variables
//
// The resolved configuration is validated before it is returned.
func Load(getenv Getenv) (Config, error) {
	cfg := Default()

	if path := getenv("CODEATLAS_CONFIG"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("read config file %q: %w", path, err)
		}
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config file %q: %w", path, err)
		}
	}

	if err := applyEnv(&cfg, getenv); err != nil {
		return Config{}, err
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func applyEnv(cfg *Config, getenv Getenv) error {
	setString(&cfg.LogLevel, getenv("CODEATLAS_LOG_LEVEL"))

	setString(&cfg.DB.DSN, getenv("CODEATLAS_DB_DSN"))
	setString(&cfg.Redis.URL, getenv("CODEATLAS_REDIS_URL"))

	setString(&cfg.HTTP.Addr, getenv("CODEATLAS_HTTP_ADDR"))
	setString(&cfg.WorkerMetricsAddr, getenv("CODEATLAS_WORKER_METRICS_ADDR"))

	setString(&cfg.Auth.SigningMethod, getenv("CODEATLAS_AUTH_SIGNING_METHOD"))
	setString(&cfg.Auth.Secret, getenv("CODEATLAS_AUTH_SECRET"))
	setString(&cfg.Auth.PrivateKeyPEM, getenv("CODEATLAS_AUTH_PRIVATE_KEY_PEM"))
	setString(&cfg.Auth.PublicKeyPEM, getenv("CODEATLAS_AUTH_PUBLIC_KEY_PEM"))
	setString(&cfg.Auth.Issuer, getenv("CODEATLAS_AUTH_ISSUER"))

	setString(&cfg.ProjectsEncryptionKey, getenv("CODEATLAS_PROJECTS_ENCRYPTION_KEY"))

	setString(&cfg.CloneCacheDir, getenv("CODEATLAS_CLONE_CACHE_DIR"))

	setString(&cfg.Embedding.Endpoint, getenv("CODEATLAS_EMBEDDING_ENDPOINT"))
	setString(&cfg.Embedding.APIKey, getenv("CODEATLAS_EMBEDDING_API_KEY"))
	setString(&cfg.Embedding.Model, getenv("CODEATLAS_EMBEDDING_MODEL"))

	setString(&cfg.Reranker.Endpoint, getenv("CODEATLAS_RERANKER_ENDPOINT"))
	setString(&cfg.Reranker.APIKey, getenv("CODEATLAS_RERANKER_API_KEY"))
	setString(&cfg.Reranker.Model, getenv("CODEATLAS_RERANKER_MODEL"))

	setString(&cfg.LLM.Endpoint, getenv("CODEATLAS_LLM_ENDPOINT"))
	setString(&cfg.LLM.APIKey, getenv("CODEATLAS_LLM_API_KEY"))
	setString(&cfg.LLM.Model, getenv("CODEATLAS_LLM_MODEL"))

	for _, e := range []envDuration{
		{"CODEATLAS_AUTH_TOKEN_TTL", &cfg.Auth.TokenTTL},
		{"CODEATLAS_AUTH_CLOCK_SKEW", &cfg.Auth.ClockSkew},
		{"CODEATLAS_HTTP_READ_TIMEOUT", &cfg.HTTP.ReadTimeout},
		{"CODEATLAS_HTTP_READ_HEADER_TIMEOUT", &cfg.HTTP.ReadHeaderTimeout},
		{"CODEATLAS_HTTP_WRITE_TIMEOUT", &cfg.HTTP.WriteTimeout},
		{"CODEATLAS_HTTP_IDLE_TIMEOUT", &cfg.HTTP.IdleTimeout},
		{"CODEATLAS_HTTP_SHUTDOWN_TIMEOUT", &cfg.HTTP.ShutdownTimeout},
		{"CODEATLAS_DB_CONNECT_TIMEOUT", &cfg.DB.ConnectTimeout},
		{"CODEATLAS_DB_QUERY_TIMEOUT", &cfg.DB.QueryTimeout},
		{"CODEATLAS_REDIS_DIAL_TIMEOUT", &cfg.Redis.DialTimeout},
		{"CODEATLAS_REDIS_READ_TIMEOUT", &cfg.Redis.ReadTimeout},
		{"CODEATLAS_REDIS_WRITE_TIMEOUT", &cfg.Redis.WriteTimeout},
		{"CODEATLAS_RELAY_POLL_INTERVAL", &cfg.Relay.PollInterval},
		{"CODEATLAS_EMBEDDING_CALL_TIMEOUT", &cfg.Embedding.CallTimeout},
		{"CODEATLAS_RERANKER_BUDGET", &cfg.Reranker.Budget},
		{"CODEATLAS_RERANKER_CALL_TIMEOUT", &cfg.Reranker.CallTimeout},
		{"CODEATLAS_LLM_CALL_TIMEOUT", &cfg.LLM.CallTimeout},
		{"CODEATLAS_LLM_ANSWER_BUDGET", &cfg.LLM.AnswerBudget},
	} {
		if err := setDuration(e.target, getenv(e.key)); err != nil {
			return fmt.Errorf("env %s: %w", e.key, err)
		}
	}

	for _, e := range []envFloat{
		{"CODEATLAS_SEARCH_HYBRID_VECTOR_WEIGHT", &cfg.Search.HybridVectorWeight},
		{"CODEATLAS_SEARCH_HYBRID_IDENTIFIER_VECTOR_WEIGHT", &cfg.Search.HybridIdentifierVectorWeight},
	} {
		if err := setFloat(e.target, getenv(e.key)); err != nil {
			return fmt.Errorf("env %s: %w", e.key, err)
		}
	}

	for _, e := range []envInt{
		{"CODEATLAS_DB_MAX_CONNS", &cfg.DB.MaxConns},
		{"CODEATLAS_DB_MIN_CONNS", &cfg.DB.MinConns},
		{"CODEATLAS_REDIS_POOL_SIZE", &cfg.Redis.PoolSize},
		{"CODEATLAS_RELAY_BATCH_SIZE", &cfg.Relay.BatchSize},
		{"CODEATLAS_WORKER_POOL_SIZE", &cfg.WorkerPoolSize},
		{"CODEATLAS_WORKER_FILE_CONCURRENCY", &cfg.WorkerFileConcurrency},
		{"CODEATLAS_SNAPSHOT_RETENTION", &cfg.SnapshotRetention},
		{"CODEATLAS_EMBEDDING_BATCH_SIZE", &cfg.Embedding.BatchSize},
		{"CODEATLAS_EMBEDDING_CONCURRENCY", &cfg.Embedding.Concurrency},
		{"CODEATLAS_EMBEDDING_MAX_CONCURRENCY", &cfg.Embedding.MaxConcurrency},
		{"CODEATLAS_EMBEDDING_MAX_RETRIES", &cfg.Embedding.MaxRetries},
		{"CODEATLAS_RERANKER_MAX_RETRIES", &cfg.Reranker.MaxRetries},
		{"CODEATLAS_RERANKER_MAX_CANDIDATES", &cfg.Reranker.MaxCandidates},
		{"CODEATLAS_LLM_MAX_TOKENS", &cfg.LLM.MaxTokens},
		{"CODEATLAS_LLM_MAX_RETRIES", &cfg.LLM.MaxRetries},
	} {
		if err := setInt(e.target, getenv(e.key)); err != nil {
			return fmt.Errorf("env %s: %w", e.key, err)
		}
	}
	return nil
}

type envDuration struct {
	key    string
	target *time.Duration
}

type envInt struct {
	key    string
	target *int
}

type envFloat struct {
	key    string
	target *float64
}

// Validate enforces the resilience invariants: required connection strings are
// present and every timeout / pool size is strictly positive.
func (c Config) Validate() error {
	if c.DB.DSN == "" {
		return fmt.Errorf("config: CODEATLAS_DB_DSN (db.dsn) is required")
	}
	if c.Redis.URL == "" {
		return fmt.Errorf("config: CODEATLAS_REDIS_URL (redis.url) is required")
	}
	if c.HTTP.Addr == "" {
		return fmt.Errorf("config: http.addr is required")
	}

	positiveDurations := map[string]time.Duration{
		"http.read_timeout":        c.HTTP.ReadTimeout,
		"http.read_header_timeout": c.HTTP.ReadHeaderTimeout,
		"http.write_timeout":       c.HTTP.WriteTimeout,
		"http.idle_timeout":        c.HTTP.IdleTimeout,
		"http.shutdown_timeout":    c.HTTP.ShutdownTimeout,
		"db.connect_timeout":       c.DB.ConnectTimeout,
		"db.query_timeout":         c.DB.QueryTimeout,
		"redis.dial_timeout":       c.Redis.DialTimeout,
		"redis.read_timeout":       c.Redis.ReadTimeout,
		"redis.write_timeout":      c.Redis.WriteTimeout,
		"relay.poll_interval":      c.Relay.PollInterval,
		"reranker.budget":          c.Reranker.Budget,
		"reranker.call_timeout":    c.Reranker.CallTimeout,
		"llm.call_timeout":         c.LLM.CallTimeout,
		"llm.answer_budget":        c.LLM.AnswerBudget,
	}
	for name, d := range positiveDurations {
		if d <= 0 {
			return fmt.Errorf("config: %s must be > 0, got %s", name, d)
		}
	}

	// embedding.max_concurrency is intentionally excluded: a value <= 0 disables
	// the global concurrent-call cap (unlimited), which is valid in development.
	positiveInts := map[string]int{
		"db.max_conns":            c.DB.MaxConns,
		"redis.pool_size":         c.Redis.PoolSize,
		"relay.batch_size":        c.Relay.BatchSize,
		"worker_pool_size":        c.WorkerPoolSize,
		"worker_file_concurrency": c.WorkerFileConcurrency,
		"snapshot_retention":      c.SnapshotRetention,
		"embedding.batch_size":    c.Embedding.BatchSize,
		"embedding.concurrency":   c.Embedding.Concurrency,
		"embedding.max_retries":   c.Embedding.MaxRetries,
		"reranker.max_candidates": c.Reranker.MaxCandidates,
		"llm.max_tokens":          c.LLM.MaxTokens,
	}
	for name, v := range positiveInts {
		if v <= 0 {
			return fmt.Errorf("config: %s must be > 0, got %d", name, v)
		}
	}
	// Hybrid search weights are the α used as the RRF side weight; they must be a
	// real weight in (0,1]. Unlike the engine's normalized() snapping, config fails
	// fast so a misconfigured deployment is rejected at load, consistent with the
	// other validated knobs.
	if c.Search.HybridVectorWeight <= 0 || c.Search.HybridVectorWeight > 1 {
		return fmt.Errorf("config: search.hybrid_vector_weight must be in (0,1], got %v", c.Search.HybridVectorWeight)
	}
	if c.Search.HybridIdentifierVectorWeight <= 0 || c.Search.HybridIdentifierVectorWeight > 1 {
		return fmt.Errorf("config: search.hybrid_identifier_vector_weight must be in (0,1], got %v", c.Search.HybridIdentifierVectorWeight)
	}
	// llm.max_retries == 0 is valid (no retries); only a negative value is rejected.
	if c.LLM.MaxRetries < 0 {
		return fmt.Errorf("config: llm.max_retries must be >= 0, got %d", c.LLM.MaxRetries)
	}
	// reranker.max_retries == 0 is valid (no retries); only a negative value is rejected.
	if c.Reranker.MaxRetries < 0 {
		return fmt.Errorf("config: reranker.max_retries must be >= 0, got %d", c.Reranker.MaxRetries)
	}
	if c.DB.MinConns < 0 {
		return fmt.Errorf("config: db.min_conns must be >= 0, got %d", c.DB.MinConns)
	}
	if c.DB.MinConns > c.DB.MaxConns {
		return fmt.Errorf("config: db.min_conns (%d) must not exceed db.max_conns (%d)", c.DB.MinConns, c.DB.MaxConns)
	}
	if err := c.Auth.validate(); err != nil {
		return err
	}
	return nil
}

// validate enforces the auth invariants. Key material is optional (an
// unconfigured gateway is a valid health-only deployment), but the signing
// method must be known and the timing values sane.
func (a AuthConfig) validate() error {
	switch a.SigningMethod {
	case "HS256", "RS256":
	default:
		return fmt.Errorf("config: auth.signing_method must be HS256 or RS256, got %q", a.SigningMethod)
	}
	if a.TokenTTL <= 0 {
		return fmt.Errorf("config: auth.token_ttl must be > 0, got %s", a.TokenTTL)
	}
	if a.ClockSkew < 0 {
		return fmt.Errorf("config: auth.clock_skew must be >= 0, got %s", a.ClockSkew)
	}
	return nil
}

func setString(target *string, v string) {
	if v != "" {
		*target = v
	}
}

func setDuration(target *time.Duration, v string) error {
	if v == "" {
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", v, err)
	}
	*target = d
	return nil
}

func setInt(target *int, v string) error {
	if v == "" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fmt.Errorf("invalid integer %q: %w", v, err)
	}
	*target = n
	return nil
}

func setFloat(target *float64, v string) error {
	if v == "" {
		return nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return fmt.Errorf("invalid float %q: %w", v, err)
	}
	*target = f
	return nil
}
