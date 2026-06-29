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

	HTTP  HTTPConfig  `yaml:"http"`
	DB    DBConfig    `yaml:"db"`
	Redis RedisConfig `yaml:"redis"`
	Relay RelayConfig `yaml:"relay"`
	// WorkerPoolSize bounds the number of concurrently processed background jobs.
	WorkerPoolSize int `yaml:"worker_pool_size"`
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
		WorkerPoolSize: 10,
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

	for _, e := range []envDuration{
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
	} {
		if err := setDuration(e.target, getenv(e.key)); err != nil {
			return fmt.Errorf("env %s: %w", e.key, err)
		}
	}

	for _, e := range []envInt{
		{"CODEATLAS_DB_MAX_CONNS", &cfg.DB.MaxConns},
		{"CODEATLAS_DB_MIN_CONNS", &cfg.DB.MinConns},
		{"CODEATLAS_REDIS_POOL_SIZE", &cfg.Redis.PoolSize},
		{"CODEATLAS_RELAY_BATCH_SIZE", &cfg.Relay.BatchSize},
		{"CODEATLAS_WORKER_POOL_SIZE", &cfg.WorkerPoolSize},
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
	}
	for name, d := range positiveDurations {
		if d <= 0 {
			return fmt.Errorf("config: %s must be > 0, got %s", name, d)
		}
	}

	positiveInts := map[string]int{
		"db.max_conns":     c.DB.MaxConns,
		"redis.pool_size":  c.Redis.PoolSize,
		"relay.batch_size": c.Relay.BatchSize,
		"worker_pool_size": c.WorkerPoolSize,
	}
	for name, v := range positiveInts {
		if v <= 0 {
			return fmt.Errorf("config: %s must be > 0, got %d", name, v)
		}
	}
	if c.DB.MinConns < 0 {
		return fmt.Errorf("config: db.min_conns must be >= 0, got %d", c.DB.MinConns)
	}
	if c.DB.MinConns > c.DB.MaxConns {
		return fmt.Errorf("config: db.min_conns (%d) must not exceed db.max_conns (%d)", c.DB.MinConns, c.DB.MaxConns)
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
