# codeatlas

codeatlas is a **Repository Intelligence RAG Agent**: it analyzes a software project's repository, ADRs, documentation, and technical artifacts, then answers developer questions ("Where is authorization implemented?", "Why was PostgreSQL chosen?") by retrieving grounded evidence, assembling context, and passing it to an LLM — every answer cites the concrete files or documents that support it. See `meta/architecture/inputs/vision.md` for the full product vision.

**Architecture:** modular monolith in a single Go binary (ADR-0010) — bounded contexts share one PostgreSQL + pgvector store and communicate exclusively through the platform transactional outbox/events bus (ADR-0011).

## Quick start

```sh
# 1. Set required environment variables
export CODEATLAS_DB_DSN="postgres://app:app@localhost:5432/codeatlas?sslmode=disable"
export CODEATLAS_REDIS_URL="redis://localhost:6379"

# 2. Start local infrastructure (Postgres + Redis via Docker Compose)
make up

# 3. Apply database migrations
make migrate

# 4. Run the application
make run

# 5. Unit tests (no infra required)
make test

# 6. Integration tests (requires running infra)
make test-integration
```

Optional: override any value on the command line — `make run DB_DSN=postgres://...` — or point `CODEATLAS_CONFIG` at a YAML file for a full configuration baseline.

## Repository layout

```
cmd/codeatlas/          # Binary entry point; dispatches serve / worker / migrate
app/
  server/               # HTTP API server (health checks; feature endpoints added by later cards)
  worker/               # Background job runner (outbox relay)
internal/
  platform/             # Shared infrastructure: config, postgres, redisclient, migrate, events, log
  projectmanagement/    # CTX-001 — project and repository lifecycle
  ingestion/            # CTX-002 — clone, parse, chunk, embed, store
  retrieval/            # CTX-003 — hybrid search, reranking, LLM generation with citations
  agentmemory/          # CTX-004 — stable project knowledge across conversations
  evaluation/           # CTX-005 — RAG quality evaluation datasets and runs
  observability/        # CTX-006 — cross-cutting metrics and logs
meta/architecture/      # C4 diagrams, ADRs, domain model, requirements traceability
```

## See also

- `meta/architecture/` — C4 diagrams, resolved and open ADRs, domain glossary
- `meta/kanban/` — cards (work items) and the project board
