# codeatlas — Implementation Gantt

_Generated: 2026-06-29. Topological sort by `Depends on`; waves derive from longest-path grouping._

```mermaid
gantt
    title codeatlas Implementation Plan
    dateFormat  X
    axisFormat  Day %j

    section Wave 1
    CARD-001 Platform foundation          :card1,  0, 3d

    section Wave 2
    CARD-002 Auth & JWT gateway           :card2,  after card1, 2d
    CARD-016 Platform Observability       :card16, after card1, 3d

    section Wave 3
    CARD-003 Project Management context   :card3,  after card2, 3d

    section Wave 4
    CARD-004 Ingestion pipeline core      :card4,  after card3, 3d

    section Wave 5
    CARD-005 Chunking & embeddings        :card5,  after card4, 3d
    CARD-017 Worker scale-out             :card17, after card4, 2d

    section Wave 6
    CARD-006 Vector retrieval & context   :card6,  after card5, 3d
    CARD-010 Incremental reindex          :card10, after card5, 2d
    CARD-012 AST-aware chunking           :card12, after card5, 3d

    section Wave 7
    CARD-007 Answer generation            :card7,  after card6, 3d
    CARD-008 Hybrid search (FTS+HNSW)    :card8,  after card6, 2d

    section Wave 8
    CARD-009 Reranking                    :card9,  after card8, 2d
    CARD-011 LLM data policy              :card11, after card7, 2d
    CARD-013 Risk analysis & onboarding   :card13, after card7, 2d
    CARD-014 Agent Memory context         :card14, after card7, 2d
    CARD-015 Quality Evaluation context   :card15, after card7, 3d
```

## Wave breakdown

| Wave | Cards | Parallel capacity |
|------|-------|-------------------|
| 1 | CARD-001 | 1 track |
| 2 | CARD-002, CARD-016 | 2 parallel |
| 3 | CARD-003 | 1 track |
| 4 | CARD-004 | 1 track |
| 5 | CARD-005, CARD-017 | 2 parallel |
| 6 | CARD-006, CARD-010, CARD-012 | 3 parallel |
| 7 | CARD-007, CARD-008 | 2 parallel |
| 8 | CARD-009, CARD-011, CARD-013, CARD-014, CARD-015 | 5 parallel |

**Critical path (sequential):** CARD-001 → CARD-002 → CARD-003 → CARD-004 → CARD-005 → CARD-006 → CARD-007 → CARD-015 = 3+2+3+3+3+3+3+3 = **23d**
