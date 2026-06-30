# Kanban Board

_Generated: 2026-06-30 · 17 cards · Wave 6 of 8 complete_

## done (10)

| Card | Title | Pri | Cat | Est | Score | Merge |
|------|-------|-----|-----|-----|-------|-------|
| CARD-001 | Platform foundation & modular-monolith skeleton | P1 | enabler | 3d | 8.0 | d9f2675 |
| CARD-002 | Auth & identity / JWT gateway | P1 | enabler | 2d | 8.5 | 5498c86 |
| CARD-016 | Platform Observability | P2 | enabler | 3d | 8.5 | 87ceb8f |
| CARD-003 | Project Management context | P1 | feature | 3d | 9.0 | a009222 |
| CARD-004 | Ingestion pipeline core | P1 | enabler | 3d | 8.5 | df55ce3 |
| CARD-005 | Chunking & embeddings (text) + chunk store | P1 | feature | 3d | 9.0 | c6e384a |
| CARD-017 | Ingestion worker scale-out + throughput | P2 | enabler | 2d | 8.8 | 21a13a8 |
| CARD-006 | Vector retrieval + query + context assembler | P1 | feature | 3d | 9.0 | beb2488 |
| CARD-012 | AST-aware chunking (Go/Java/SQL) | P2 | feature | 3d | 9.0 | c4ec9a1 |
| CARD-010 | Incremental reindex + content-hash reuse | P2 | feature | 2d | 9.0 | 5e7b461 |

## ready (7)

| Card | Title | Pri | Cat | Est | Skill | Depends on |
|------|-------|-----|-----|-----|-------|------------|
| CARD-007 | Answer generation + LLM ACL + citations | P1 | feature | 3d | golang-pro | CARD-006 ✓ |
| CARD-008 | Hybrid search (FTS + pgvector HNSW) | P2 | feature | 2d | golang-pro | CARD-006 ✓ |
| CARD-009 | Reranking (optional with fallback) | P2 | feature | 2d | golang-pro | CARD-008 |
| CARD-011 | LLM data policy (allow/deny/mask) | P2 | compliance | 2d | golang-pro | CARD-007 |
| CARD-013 | Risk analysis + onboarding modes | P3 | feature | 2d | golang-pro | CARD-007 |
| CARD-014 | Agent Memory context | P3 | feature | 2d | golang-pro | CARD-007 |
| CARD-015 | Quality Evaluation context | P3 | feature | 3d | golang-pro | CARD-007 |

## Wave status

- **Wave 1** ✓ CARD-001 (8.0) · **Wave 2** ✓ 002 (8.5) 016 (8.5) · **Wave 3** ✓ 003 (9.0)
- **Wave 4** ✓ 004 (8.5) · **Wave 5** ✓ 005 (9.0) 017 (8.8)
- **Wave 6** ✓ 006 (9.0) 012 (9.0) 010 (9.0)
- **Wave 7** (next) — CARD-007 (answer generation — completes the cited-answer loop) + CARD-008 (hybrid search), both unblocked by CARD-006 ✓
