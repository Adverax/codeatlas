# CARD-001: Platform foundation & modular-monolith skeleton

**Status:** done
**Priority:** P1
**Category:** enabler
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/001-platform-foundation
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-1
**Depends on:** —
**Review score:** 8.0
**Started:** 2026-06-29T09:36:17Z
**Closed:** 2026-06-29T10:15:48Z
**Actual:** 0.1d
**Merge commit:** d9f2675
**Blocked by:** —

## What to implement

Bootstrap the Go module (`go.mod`) and establish the `internal/` bounded-context layout that every subsequent card depends on. Each context directory (`internal/projectmanagement/`, `internal/ingestion/`, `internal/retrieval/`, `internal/agentmemory/`, `internal/evaluation/`, `internal/observability/`) must be created with its top-level package stubs, enforcing the isolation required by ADR-0010 (modular monolith, shared PostgreSQL+pgvector).

Implement a config loader (e.g. `internal/platform/config/`) that reads from environment variables and YAML, wiring PostgreSQL (with pgvector extension enabled) and Redis connection pools. Database migration tooling (e.g. `golang-migrate`) must be set up so future cards can add schema migrations without friction.

Create the transactional outbox table and its relay skeleton (`internal/platform/events/` or `internal/*/events/`). The relay polls the outbox and publishes events to in-process subscribers; this is the integration bus for all contexts (ADR-0011, ADR-0006). The relay must be idempotent — processed rows are marked delivered, not deleted.

Wire the two application entrypoints: `app/server` (HTTP API server) and `app/worker` (background job runner). Both must share the same config and database pool. CON-001 (Go + PostgreSQL + Redis + outbox) and CON-004 (Docker Compose for local dev) are satisfied here — add a `docker-compose.yml` with app, postgres/pgvector, and redis services.

## Acceptance criteria

_No FR or NFR are directly gated on this card — it is a pure enabler. The following constraints are satisfied by design:_

- CON-001: Go binary, PostgreSQL+pgvector, Redis, and PostgreSQL outbox are all wired.
- CON-004: `docker-compose.yml` provides local dev environment with postgres/pgvector and redis.

## Architecture context

- **FR:** —
- **NFR:** —
- **ADR:** ADR-0010, ADR-0011
- **Components:** COMP-005 (auth/platform, stub), outbox relay (`internal/platform/events/**`), shared infra (`internal/platform/**`)
- **Trace:** meta/architecture/trace.yml

## Worktree notes

Implemented by golang-pro. No blockers.

**Module & layout** — `go.mod` (module `github.com/adverax/codeatlas`, Go 1.25; deps: pgx/v5, go-redis/v9, yaml.v3, google/uuid for the integration test). Bounded-context skeleton under `internal/` with package `doc.go` stubs for all six contexts (`projectmanagement`, `ingestion`, `retrieval`, `agentmemory`, `evaluation`, `observability`), each documenting the NFR-007 no-cross-import rule. Shared infra under `internal/platform/`.

**Config** (`internal/platform/config`) — env-first loader with optional YAML base (`CODEATLAS_CONFIG`); env always wins. Reads `CODEATLAS_DB_DSN` / `CODEATLAS_REDIS_URL` (matches Makefile/compose) plus tunables for HTTP/DB/Redis timeouts, pool sizes, relay poll interval/batch, worker pool size. `Validate()` rejects missing DSNs and any non-positive timeout/pool (resilience §3). Unit-tested (defaults, env override, YAML+env precedence, invalid duration, positive-constraint table).

**Connections** — `internal/platform/postgres` (pgxpool with connect timeout + bounded Ping + `Healthcheck`) and `internal/platform/redisclient` (parsed URL + dial/read/write timeouts + pool size + `Healthcheck`).

**Migrations** (`internal/platform/migrate`) — app-managed runner with `//go:embed migrations/*.sql`, `schema_migrations` tracking, per-migration transactions, `Up`/`Down`. Migrations: `0001_extensions` (pgvector, ADR-0013) and `0002_outbox`. Driven by `codeatlas migrate up|down`. Unit-tested parse/order; CLI up/down verified live.

**Outbox + relay** (`internal/platform/events`, ADR-0011) — `Event` (event_id/version/correlation/causation), `Write(ctx, pgx.Tx, Event)` for dual-write-free atomic publication (`ON CONFLICT (event_id) DO NOTHING`), `Relay` polling `Store` with typed + `"*"` wildcard subscribers (CTX-006 fan-out), at-least-once (rows marked delivered, never deleted), per-aggregate ordering preserved on failure, ctx-cancel shutdown. `PgStore` is the pgx-backed `Store`. Relay logic fully unit-tested via in-memory fake store (delivery, wildcard, failure-retry, ordering, idempotency, cancel).

**Entrypoints** — `cmd/codeatlas` dispatches `serve`/`worker`/`migrate` (help works without config). `app/server` serves `/healthz` (liveness) + `/readyz` (readiness pings DB+Redis, flips unhealthy on shutdown), panic-recovery middleware, full HTTP timeouts, graceful drain. `app/worker` runs the relay with `signal.NotifyContext` graceful shutdown. Both own and close their own pool/Redis.

**Compose (CON-004)** — harness-managed `docker-compose.yml` (postgres/pgvector + redis) left untouched; added auto-merged `docker-compose.override.yml` with `app`/`worker`/`migrate` services + multi-stage `Dockerfile` + `.dockerignore`. `docker compose config` merge validated.

**Verification** — `go build ./...`, `go vet ./...`, `go test ./...`, and `go test -race ./...` all green (unit suite needs no infra). Integration test (`test/integration`, build tag `integration`) ran green against a live pgvector container: migrate up → write event in tx → relay delivers → row marked delivered → second poll delivers 0 (idempotent). CLI `migrate up`/`down` round-trip verified live.

---

### Review cycle (kanban)

- **Build gate:** `go build ./...` + `go test ./...` PASSED (pre- and post-fix).
- **Review cycle 1/3 — score 8.0** — crit 0, imp 1, minor 6. Important: `app/server` `BaseContext` returned the signal-cancellable ctx (defeats graceful drain). → forge:fix.
- **Fix applied:** BaseContext → `context.Background()`; +migrate advisory lock; +UUID validation in `Event.Validate()`; +poison-message threshold warning (`RecordFailure` → `(int, error)`); corrected 0002_outbox SQL header comments.
- **Review cycle 2/3 — score 8.0** — all 5 cycle-1 findings ✓ resolved. crit 0, imp 1 (NEW): outbox BIGSERIAL commit-visibility ordering gap.
- **[Adversarial] dropped** the cycle-2 Important finding — REFUTED: latent, cannot manifest in CARD-001 (no producers exist; single-threaded relay holds back failed aggregates; ADR-0011 at-least-once + idempotent-consumer contract holds). Confirmed crit/imp = 0.
- **[Deferred → CARD-004]** Per-aggregate ordering under concurrent same-aggregate producers: the first producer card must serialize same-aggregate writes (or add a visibility-aware fetch / high-watermark drain). Document the precondition in the events package when producers land.
- **AC gate:** PASS — CON-001 + CON-004 verified with fresh evidence (live integration test green).
- **Severity gate:** score 8.0 ≥ 8, confirmed crit/imp = 0 → success.
