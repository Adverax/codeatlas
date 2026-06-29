# internal/platform

Shared infrastructure packages used by every bounded context. No business logic lives here — only the wiring that connects the application to its external dependencies (PostgreSQL, Redis) and the cross-cutting concerns that every context needs (configuration, logging, schema migrations, event transport).

## Architecture

```
platform/
  config/         # Runtime configuration
  postgres/       # PostgreSQL connection pool
  redisclient/    # Redis client
  migrate/        # Schema migration runner + embedded SQL
  events/         # Transactional outbox and relay (integration bus)
  log/            # Structured logger
```

All bounded contexts import from `internal/platform`; `internal/platform` does not import any context package.

## Packages

| Package | Description |
|---|---|
| `config` | Loads runtime configuration from environment variables (always takes precedence) with an optional YAML baseline (`CODEATLAS_CONFIG`). `CODEATLAS_DB_DSN` and `CODEATLAS_REDIS_URL` are required; all timeouts and pool sizes are validated to be strictly positive at load time. |
| `postgres` | Builds the shared `pgxpool.Pool` (PostgreSQL + pgvector) from `config.DBConfig` and exposes a `Healthcheck` used by the readiness endpoint. The single pool is shared by all bounded contexts (ADR-0010). |
| `redisclient` | Connects to Redis from `config.RedisConfig` and exposes a `Healthcheck`. Used for the ingestion job queue, caching, and rate limiting (ADR-0015). |
| `migrate` | Application-managed schema migration runner. SQL files (named `<version>_<name>.up|down.sql`) are embedded in the binary via `go:embed`; `migrate.Up` / `migrate.Down` apply or revert them inside individual transactions, serialised with a PostgreSQL session advisory lock. Invoked via `codeatlas migrate up\|down`. |
| `events` | Transactional outbox and in-process relay forming the cross-context integration bus (ADR-0011). `Write(ctx, tx, Event)` inserts an event into `outbox_events` atomically with the caller's aggregate transaction (no dual write). `Relay` polls the store on a configurable interval, dispatches each event to registered `Handler` functions with at-least-once delivery, and marks rows delivered on success — rows are never deleted. |
| `log` | Constructs a JSON `slog.Logger` at the level specified in `config.LogLevel` (debug/info/warn/error). |

## Key types

| Type | Package | Description |
|---|---|---|
| `Config` | `config` | Fully-resolved runtime configuration shared by server, worker, and migrate entrypoints |
| `Event` | `events` | Domain event with UUID identity, routing type, aggregate coordinates, JSON payload, and correlation/causation IDs |
| `Relay` | `events` | Polls the outbox `Store`, dispatches events to subscribers, preserves per-aggregate ordering on failure |
| `Store` | `events` | Interface over the outbox persistence layer; production impl is `PgStore` (store_pg.go) |
| `Migration` | `migrate` | A parsed up/down SQL pair with a monotonic version number |

## See also

- `meta/architecture/decisions/adr/0010-deployment-topology.md` — single binary, single shared store
- `meta/architecture/decisions/adr/0011-event-transport.md` — outbox/relay as the integration bus
