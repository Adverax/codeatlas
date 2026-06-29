# Kanban Board

_Generated: 2026-06-29 · 17 cards · Wave 5 of 8 complete_

## done (7)

| Card | Title | Pri | Cat | Est | Actual | Score | Merge |
|------|-------|-----|-----|-----|--------|-------|-------|
| CARD-001 | Platform foundation & modular-monolith skeleton | P1 | enabler | 3d | 0.1d | 8.0 | d9f2675 |
| CARD-002 | Auth & identity / JWT gateway | P1 | enabler | 2d | 0.1d | 8.5 | 5498c86 |
| CARD-016 | Platform Observability | P2 | enabler | 3d | 0.1d | 8.5 | 87ceb8f |
| CARD-003 | Project Management context | P1 | feature | 3d | 0.1d | 9.0 | a009222 |
| CARD-004 | Ingestion pipeline core | P1 | enabler | 3d | 0.5d | 8.5 | df55ce3 |
| CARD-005 | Chunking & embeddings (text) + chunk store | P1 | feature | 3d | 0.1d | 9.0 | c6e384a |
| CARD-017 | Ingestion worker scale-out + throughput | P2 | enabler | 2d | 0.1d | 8.8 | 21a13a8 |

## ready (10)

| Card | Title | Pri | Cat | Est | Skill | Depends on |
|------|-------|-----|-----|-----|-------|------------|
| CARD-006 | Vector retrieval + query + context assembler | P1 | feature | 3d | golang-pro | CARD-005 ✓ |
| CARD-007 | Answer generation + LLM ACL + citations | P1 | feature | 3d | golang-pro | CARD-006 |
| CARD-008 | Hybrid search (FTS + pgvector HNSW) | P2 | feature | 2d | golang-pro | CARD-006 |
| CARD-009 | Reranking (optional with fallback) | P2 | feature | 2d | golang-pro | CARD-008 |
| CARD-010 | Incremental reindex + content-hash reuse | P2 | feature | 2d | golang-pro | CARD-005 ✓ |
| CARD-011 | LLM data policy (allow/deny/mask) | P2 | compliance | 2d | golang-pro | CARD-007 |
| CARD-012 | AST-aware chunking (Go/Java/SQL) | P2 | feature | 3d | golang-pro | CARD-005 ✓ |
| CARD-013 | Risk analysis + onboarding modes | P3 | feature | 2d | golang-pro | CARD-007 |
| CARD-014 | Agent Memory context | P3 | feature | 2d | golang-pro | CARD-007 |
| CARD-015 | Quality Evaluation context | P3 | feature | 3d | golang-pro | CARD-007 |

## Wave status

- **Wave 1** ✓ — CARD-001 (8.0)
- **Wave 2** ✓ — CARD-002 (8.5), CARD-016 (8.5)
- **Wave 3** ✓ — CARD-003 (9.0)
- **Wave 4** ✓ — CARD-004 (8.5)
- **Wave 5** ✓ — CARD-005 (9.0), CARD-017 (8.8)
- **Wave 6** (next) — CARD-006 (retrieval) · CARD-010 (incremental reindex) · CARD-012 (AST chunking) — all unblocked by CARD-005 ✓, run in parallel
