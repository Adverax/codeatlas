# internal/ingestion — CTX-002 Ingestion

The ingestion bounded context: turns a connected repository into indexed, embeddable
content. It is the system's first event consumer and first competing-consumer worker.

## Flow

```
RepositoryConnected / ReindexTriggered (outbox)        ← consumer.go (POL-001/POL-002)
  → enqueue IngestionJob (idempotent: UUIDv5 of trigger id)   ← queue/ (Redis)
  → worker claims job (Lua-atomic, deadline-scored ZSET)      ← queue/ + job/worker.go
  → orchestrate: clone → detect/exclude → per-file:           ← job/orchestrator.go
        secret-scan (pre-index gate) → chunk/embed (Indexer)
     → snapshot → complete                                    ← job/, jobpg/
  → IngestionJob* / File* / SecretDetected events (outbox, same tx as state change)
```

## Packages

- **job/** — `IngestionJob` aggregate (AGG-002; INV-003 terminal-frozen, INV-004 failed
  records, INV-005 completed⇒snapshot_id, property-tested), the orchestrator, the consumer
  (POL-001/002), the competing-consumer worker, and the `Indexer` port (CARD-005 fills it).
- **queue/** — Redis competing-consumer queue. A shared deadline-scored ZSET
  (`ingestion:jobs:processing`) + owners hash; Lua-atomic claim/reclaim/ack/nack/heartbeat,
  owner-fenced. A janitor (`ReclaimExpired`) re-queues jobs whose claim deadline lapsed —
  crash recovery is independent of worker identity (ADR-0015, NFR-008).
- **clone/** — repo cloner / Git ACL (CTX-002's own git access, not CTX-001's). HTTPS-only;
  the PAT is passed via child-process env (`GIT_CONFIG_*` http.extraHeader), never on argv,
  in the URL, or in `.git/config`. Errors are token-redacted.
- **detect/** — language/type detection + exclusion filter (glob + `!` re-include); a
  non-overridable core exclusion set (`.git/`) always applies.
- **secret/** — gitleaks-style scanner (curated regex + Shannon entropy + always-skip
  `.env`/certs), ADR-0014. A hit excludes the whole file pre-index (POL-003). `Finding`
  structurally cannot hold the secret value; `SecretDetected` carries only path + type
  (NFR-005, INV-008 — zero secret values reach chunks, events, logs, or external calls).
- **events/** — typed event constructors; written via the platform outbox in the same tx.
- **jobpg/** — pgx store; the DB is the single-writer authority (status-guarded UPDATEs →
  `ErrLostClaim`; `UNIQUE(job_id, file_path)` + `ON CONFLICT DO NOTHING`).

Single-writer-per-job ordering (CARD-001's deferred precondition): the Redis claim makes it
likely and the DB guards make it correct — a lapsed-claim re-queue can never produce a
duplicate event series or duplicate outcomes.

Token resolution: the clone PAT (encrypted by CTX-001) is fetched via the shared-kernel
`internal/platform/credentials` resolver (token_ref → decrypted token), so ingestion never
imports CTX-001 and the secret never travels in an event.
