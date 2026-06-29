# Kanban Board

_Generated: 2026-06-29. All 17 cards are in `ready` state (greenfield — no work has started)._

---

## Ready (17)

| Card | Title | Priority | Category | Estimate | Skill | Depends on |
|------|-------|----------|----------|----------|-------|------------|
| CARD-001 | Platform foundation & modular-monolith skeleton | P1 | enabler | 3d | golang-pro | — |
| CARD-002 | Auth & identity / JWT gateway | P1 | enabler | 2d | golang-pro | CARD-001 |
| CARD-003 | Project Management context | P1 | feature | 3d | golang-pro | CARD-001, CARD-002 |
| CARD-004 | Ingestion pipeline core | P1 | enabler | 3d | golang-pro | CARD-001, CARD-003 |
| CARD-005 | Chunking & embeddings (text-level) + chunk store | P1 | feature | 3d | golang-pro | CARD-004 |
| CARD-006 | Vector retrieval + query/conversation + context assembler | P1 | feature | 3d | golang-pro | CARD-005 |
| CARD-007 | Answer generation + LLM ACL + citations | P1 | feature | 3d | golang-pro | CARD-006 |
| CARD-008 | Hybrid search (FTS + pgvector HNSW) | P2 | feature | 2d | golang-pro | CARD-006 |
| CARD-009 | Reranking (optional with fallback) | P2 | feature | 2d | golang-pro | CARD-008 |
| CARD-010 | Incremental reindex + content-hash reuse + snapshot retention | P2 | feature | 2d | golang-pro | CARD-005 |
| CARD-011 | LLM data policy (allow/deny/mask) | P2 | compliance | 2d | golang-pro | CARD-007 |
| CARD-012 | AST-aware chunking (Go/Java/SQL) | P2 | feature | 3d | golang-pro | CARD-005 |
| CARD-013 | Risk analysis + onboarding modes | P3 | feature | 2d | golang-pro | CARD-007 |
| CARD-014 | Agent Memory context | P3 | feature | 2d | golang-pro | CARD-007 |
| CARD-015 | Quality Evaluation context | P3 | feature | 3d | golang-pro | CARD-007 |
| CARD-016 | Platform Observability | P2 | enabler | 3d | golang-pro | CARD-001 |
| CARD-017 | Ingestion worker scale-out + throughput | P2 | enabler | 2d | golang-pro | CARD-004 |
