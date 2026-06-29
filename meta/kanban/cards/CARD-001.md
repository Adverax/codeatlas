# CARD-001: Platform foundation & modular-monolith skeleton

**Status:** ready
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
**Review score:** —
**Started:** —
**Closed:** —
**Actual:** —
**Merge commit:** —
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

—
