//go:build integration

// Package integration exercises the platform wiring against the real Docker
// Compose services (`make test-integration`). It opens the PostgreSQL pool and
// Redis client, runs migrations, writes an event through the outbox inside a
// transaction, drives one relay poll, and asserts the subscriber received it and
// the row was marked delivered (ADR-0010, ADR-0011).
package integration

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/adverax/codeatlas/internal/platform/config"
	"github.com/adverax/codeatlas/internal/platform/events"
	"github.com/adverax/codeatlas/internal/platform/migrate"
	"github.com/adverax/codeatlas/internal/platform/postgres"
	"github.com/adverax/codeatlas/internal/platform/redisclient"
)

func loadConfig(t *testing.T) config.Config {
	t.Helper()
	getenv := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			switch k {
			case "CODEATLAS_DB_DSN":
				return "postgres://app:app@localhost:5432/codeatlas?sslmode=disable"
			case "CODEATLAS_REDIS_URL":
				return "redis://localhost:6379"
			}
		}
		return v
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func TestPlatform_MigrateConnectAndRelay(t *testing.T) {
	cfg := loadConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := postgres.Connect(ctx, cfg.DB)
	if err != nil {
		t.Fatalf("postgres.Connect: %v", err)
	}
	defer pool.Close()

	rdb, err := redisclient.Connect(ctx, cfg.Redis)
	if err != nil {
		t.Fatalf("redisclient.Connect: %v", err)
	}
	defer func() { _ = rdb.Close() }()

	if err := redisclient.Healthcheck(ctx, rdb, cfg.Redis.ReadTimeout); err != nil {
		t.Fatalf("redis healthcheck: %v", err)
	}

	if err := migrate.Up(ctx, pool, nil); err != nil {
		t.Fatalf("migrate.Up: %v", err)
	}

	// Clean slate for a deterministic assertion.
	if _, err := pool.Exec(ctx, "DELETE FROM outbox_events"); err != nil {
		t.Fatalf("truncate outbox: %v", err)
	}

	eventID := uuid.NewString()

	// Producer path: write the event inside a transaction (dual-write-free).
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	err = events.Write(ctx, tx, events.Event{
		EventID:       eventID,
		EventType:     "project.created",
		AggregateType: "Project",
		AggregateID:   "p-integration",
		Payload:       json.RawMessage(`{"name":"integration"}`),
		CorrelationID: uuid.NewString(),
	})
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("events.Write: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// Consumer path: relay polls and dispatches.
	relay := events.NewRelay(events.NewPgStore(pool), cfg.Relay.PollInterval, cfg.Relay.BatchSize, nil)
	var received string
	relay.Subscribe("project.created", func(_ context.Context, e events.Event) error {
		received = e.EventID
		return nil
	})

	n, err := relay.PollOnce(ctx)
	if err != nil {
		t.Fatalf("relay.PollOnce: %v", err)
	}
	if n != 1 {
		t.Fatalf("delivered = %d, want 1", n)
	}
	if received != eventID {
		t.Fatalf("received event %q, want %q", received, eventID)
	}

	// The row must be marked delivered (not deleted) — at-least-once + idempotent.
	var delivered int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM outbox_events WHERE event_id = $1 AND delivered_at IS NOT NULL",
		eventID).Scan(&delivered); err != nil {
		t.Fatalf("query delivered: %v", err)
	}
	if delivered != 1 {
		t.Fatalf("delivered rows = %d, want 1 (row retained, marked delivered)", delivered)
	}

	// A second poll must not redeliver (idempotency).
	n2, err := relay.PollOnce(ctx)
	if err != nil {
		t.Fatalf("relay.PollOnce (2nd): %v", err)
	}
	if n2 != 0 {
		t.Fatalf("second poll delivered = %d, want 0", n2)
	}
}
