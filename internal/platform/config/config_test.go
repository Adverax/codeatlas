package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// envFromMap returns a Getenv backed by a map, so tests never touch the real
// process environment.
func envFromMap(m map[string]string) Getenv {
	return func(k string) string { return m[k] }
}

func TestLoad_DefaultsWithRequiredEnv(t *testing.T) {
	cfg, err := Load(envFromMap(map[string]string{
		"CODEATLAS_DB_DSN":    "postgres://app:app@localhost:5432/codeatlas?sslmode=disable",
		"CODEATLAS_REDIS_URL": "redis://localhost:6379",
	}))
	if err != nil {
		t.Fatalf("Load: unexpected error: %v", err)
	}

	if cfg.HTTP.Addr != ":8080" {
		t.Errorf("HTTP.Addr = %q, want :8080", cfg.HTTP.Addr)
	}
	if cfg.Relay.PollInterval != 500*time.Millisecond {
		t.Errorf("Relay.PollInterval = %s, want 500ms", cfg.Relay.PollInterval)
	}
	if cfg.WorkerPoolSize != 10 {
		t.Errorf("WorkerPoolSize = %d, want 10", cfg.WorkerPoolSize)
	}
}

func TestLoad_MissingRequired(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"no dsn", map[string]string{"CODEATLAS_REDIS_URL": "redis://x"}},
		{"no redis", map[string]string{"CODEATLAS_DB_DSN": "postgres://x"}},
		{"empty", map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Load(envFromMap(tt.env)); err == nil {
				t.Fatal("Load: expected error, got nil")
			}
		})
	}
}

func TestLoad_EnvOverrides(t *testing.T) {
	cfg, err := Load(envFromMap(map[string]string{
		"CODEATLAS_DB_DSN":              "postgres://x",
		"CODEATLAS_REDIS_URL":           "redis://x",
		"CODEATLAS_HTTP_ADDR":           ":9999",
		"CODEATLAS_RELAY_POLL_INTERVAL": "250ms",
		"CODEATLAS_RELAY_BATCH_SIZE":    "42",
		"CODEATLAS_WORKER_POOL_SIZE":    "7",
		"CODEATLAS_LOG_LEVEL":           "debug",
	}))
	if err != nil {
		t.Fatalf("Load: unexpected error: %v", err)
	}
	if cfg.HTTP.Addr != ":9999" {
		t.Errorf("HTTP.Addr = %q, want :9999", cfg.HTTP.Addr)
	}
	if cfg.Relay.PollInterval != 250*time.Millisecond {
		t.Errorf("Relay.PollInterval = %s, want 250ms", cfg.Relay.PollInterval)
	}
	if cfg.Relay.BatchSize != 42 {
		t.Errorf("Relay.BatchSize = %d, want 42", cfg.Relay.BatchSize)
	}
	if cfg.WorkerPoolSize != 7 {
		t.Errorf("WorkerPoolSize = %d, want 7", cfg.WorkerPoolSize)
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("LogLevel = %q, want debug", cfg.LogLevel)
	}
}

func TestLoad_InvalidDuration(t *testing.T) {
	_, err := Load(envFromMap(map[string]string{
		"CODEATLAS_DB_DSN":              "postgres://x",
		"CODEATLAS_REDIS_URL":           "redis://x",
		"CODEATLAS_RELAY_POLL_INTERVAL": "not-a-duration",
	}))
	if err == nil {
		t.Fatal("Load: expected error for invalid duration")
	}
}

func TestLoad_YAMLBaseOverriddenByEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := `
log_level: warn
http:
  addr: ":7000"
db:
  dsn: postgres://from-yaml
  max_conns: 25
redis:
  url: redis://from-yaml
worker_pool_size: 3
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	cfg, err := Load(envFromMap(map[string]string{
		"CODEATLAS_CONFIG": path,
		"CODEATLAS_DB_DSN": "postgres://from-env", // env wins over yaml
	}))
	if err != nil {
		t.Fatalf("Load: unexpected error: %v", err)
	}

	if cfg.DB.DSN != "postgres://from-env" {
		t.Errorf("DB.DSN = %q, want env override postgres://from-env", cfg.DB.DSN)
	}
	if cfg.Redis.URL != "redis://from-yaml" {
		t.Errorf("Redis.URL = %q, want yaml redis://from-yaml", cfg.Redis.URL)
	}
	if cfg.HTTP.Addr != ":7000" {
		t.Errorf("HTTP.Addr = %q, want yaml :7000", cfg.HTTP.Addr)
	}
	if cfg.DB.MaxConns != 25 {
		t.Errorf("DB.MaxConns = %d, want yaml 25", cfg.DB.MaxConns)
	}
	if cfg.LogLevel != "warn" {
		t.Errorf("LogLevel = %q, want yaml warn", cfg.LogLevel)
	}
}

func TestValidate_PositiveConstraints(t *testing.T) {
	base := func() Config {
		c := Default()
		c.DB.DSN = "postgres://x"
		c.Redis.URL = "redis://x"
		return c
	}

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"zero poll interval", func(c *Config) { c.Relay.PollInterval = 0 }},
		{"zero batch size", func(c *Config) { c.Relay.BatchSize = 0 }},
		{"zero worker pool", func(c *Config) { c.WorkerPoolSize = 0 }},
		{"zero http read timeout", func(c *Config) { c.HTTP.ReadTimeout = 0 }},
		{"zero db connect timeout", func(c *Config) { c.DB.ConnectTimeout = 0 }},
		{"negative db max conns", func(c *Config) { c.DB.MaxConns = -1 }},
		{"min exceeds max", func(c *Config) { c.DB.MinConns = 100; c.DB.MaxConns = 5 }},
		{"zero hybrid vector weight", func(c *Config) { c.Search.HybridVectorWeight = 0 }},
		{"hybrid vector weight above one", func(c *Config) { c.Search.HybridVectorWeight = 1.5 }},
		{"zero hybrid identifier weight", func(c *Config) { c.Search.HybridIdentifierVectorWeight = 0 }},
		{"negative hybrid identifier weight", func(c *Config) { c.Search.HybridIdentifierVectorWeight = -0.2 }},
		{"zero llm call timeout", func(c *Config) { c.LLM.CallTimeout = 0 }},
		{"zero llm answer budget", func(c *Config) { c.LLM.AnswerBudget = 0 }},
		{"zero llm max tokens", func(c *Config) { c.LLM.MaxTokens = 0 }},
		{"negative llm max retries", func(c *Config) { c.LLM.MaxRetries = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.mutate(&c)
			if err := c.Validate(); err == nil {
				t.Fatalf("Validate: expected error for %s", tt.name)
			}
		})
	}

	t.Run("valid passes", func(t *testing.T) {
		if err := base().Validate(); err != nil {
			t.Fatalf("Validate: unexpected error: %v", err)
		}
	})
}
