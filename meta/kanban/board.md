# Kanban Board

_Generated: 2026-06-30 · 17 cards · Wave 7 of 8 complete_

## done (12)

| Card | Title | Pri | Cat | Score | Merge |
|------|-------|-----|-----|-------|-------|
| CARD-001 | Platform foundation & modular-monolith skeleton | P1 | enabler | 8.0 | d9f2675 |
| CARD-002 | Auth & identity / JWT gateway | P1 | enabler | 8.5 | 5498c86 |
| CARD-016 | Platform Observability | P2 | enabler | 8.5 | 87ceb8f |
| CARD-003 | Project Management context | P1 | feature | 9.0 | a009222 |
| CARD-004 | Ingestion pipeline core | P1 | enabler | 8.5 | df55ce3 |
| CARD-005 | Chunking & embeddings (text) + chunk store | P1 | feature | 9.0 | c6e384a |
| CARD-017 | Ingestion worker scale-out + throughput | P2 | enabler | 8.8 | 21a13a8 |
| CARD-006 | Vector retrieval + query + context assembler | P1 | feature | 9.0 | beb2488 |
| CARD-012 | AST-aware chunking (Go/Java/SQL) | P2 | feature | 9.0 | c4ec9a1 |
| CARD-010 | Incremental reindex + content-hash reuse | P2 | feature | 9.0 | 5e7b461 |
| CARD-008 | Hybrid search (FTS + pgvector HNSW) | P2 | feature | 9.0 | d2b25bc |
| CARD-007 | Answer generation + LLM ACL + citations | P1 | feature | 9.0 | 6a8ead2 |

## ready (5)

| Card | Title | Pri | Cat | Est | Skill | Depends on |
|------|-------|-----|-----|-----|-------|------------|
| CARD-009 | Reranking (optional with fallback) | P2 | feature | 2d | golang-pro | CARD-008 ✓ |
| CARD-011 | LLM data policy (allow/deny/mask) | P2 | compliance | 2d | golang-pro | CARD-007 ✓ |
| CARD-013 | Risk analysis + onboarding modes | P3 | feature | 2d | golang-pro | CARD-007 ✓ |
| CARD-014 | Agent Memory context | P3 | feature | 2d | golang-pro | CARD-007 ✓ |
| CARD-015 | Quality Evaluation context | P3 | feature | 3d | golang-pro | CARD-007 ✓ |

## Wave status

- **Waves 1–6** ✓ (001/002/016/003/004/005/017/006/012/010)
- **Wave 7** ✓ — CARD-008 (9.0), CARD-007 (9.0) — **Increment 1 (Minimal RAG) functionally complete end-to-end**
- **Wave 8** (final, next) — CARD-009 · CARD-011 · CARD-013 · CARD-014 · CARD-015 — all unblocked, parallel

## Notes
- **UI pending** (FR-009/010/025): CARD-007 (citation/source-view panel) + CARD-013 (risk/onboarding UI) — no frontend yet; backend/API + citation data are in place. Tracked for a UI sprint (would be ADR'd as deliberate backend-first).
