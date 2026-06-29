# internal

`internal/` contains all application code that must not be imported by external modules. It is divided into two tiers: **bounded-context packages** and the shared **platform** layer.

## Architecture

```
internal/
  platform/             # Shared infrastructure (config, db, events, migrations, log)
  projectmanagement/    # CTX-001
  ingestion/            # CTX-002
  retrieval/            # CTX-003
  agentmemory/          # CTX-004
  evaluation/           # CTX-005
  observability/        # CTX-006
```

## Bounded contexts

| Package | ID | Responsibility |
|---|---|---|
| `projectmanagement` | CTX-001 | Workspace lifecycle: creating projects, connecting Git repositories, configuring exclusion rules and LLM data policies, triggering reindexing |
| `ingestion` | CTX-002 | Background pipeline: clone, parse, chunk, embed, store, and prune repository content |
| `retrieval` | CTX-003 | Hybrid search, reranking, context assembly, and LLM answer generation with citations |
| `agentmemory` | CTX-004 | Stable, source-confirmed project knowledge persisted across conversations |
| `evaluation` | CTX-005 | Evaluation datasets and runs that measure RAG pipeline quality |
| `observability` | CTX-006 | Cross-cutting context that collects metrics and logs for all pipeline stages |

Each context root contains a `doc.go` that describes the context's scope and lists its aggregate responsibilities. Domain, application, and infrastructure sub-layers are added by subsequent cards.

## Isolation rule (NFR-007)

**Contexts must not cross-import each other's packages.**

- Synchronous integration is expressed through published port interfaces (defined within the producing context and implemented by an adapter).
- Asynchronous integration is handled exclusively through the platform outbox/events bus (`internal/platform/events`, ADR-0011): a producer calls `events.Write` inside its own transaction; the `Relay` delivers the event to subscriber handlers registered by other contexts at startup.

## See also

- `internal/platform/` — shared infrastructure used by all contexts
- `meta/architecture/decisions/adr/0010-deployment-topology.md` — modular-monolith rationale
- `meta/architecture/decisions/adr/0011-event-transport.md` — outbox/relay transport decision
