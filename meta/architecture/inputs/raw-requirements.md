<!-- intake queue: formalized into requirements.yml by forge:architect-domain-extraction -->

# Raw Requirements — codeatlas

Intake queue of candidate requirements derived from `docs/requirements.ru.md`. No FR/NFR/CON IDs are assigned here; domain-extraction will formalize them. Each line is self-contained and traceable to a section.

## Project connection & ingestion (§6.1, §9)

# processed: 2026-06-29 → FR-001
- The system can create a project and connect a Git repository via URL/token. (§6.1, §19)
# processed: 2026-06-29 → FR-001, FR-015
- On connection the system clones the repository, detects languages and file types, and stores per-file metadata. (§6.1)
# processed: 2026-06-29 → FR-002
- The system excludes irrelevant content from indexing: `.git`, `node_modules`, `vendor` (unless explicitly enabled by the user), build artifacts, binary files, and files marked as generated. (§6.1)
# processed: 2026-06-29 → FR-015
- The first-time ingestion pipeline runs these steps in order: clone repo, detect structure, select indexable files, parse files, split into chunks, generate embeddings, save chunks and embeddings, build keyword index, mark snapshot as indexed. (§9.1)
# processed: 2026-06-29 → FR-014, FR-015 (Snapshot → TERM-003, AGG-002)
- The system stores a repository snapshot capturing commit hash, branch, indexed_at, and status at the time of indexing. (§8.1, §9.1)
# processed: 2026-06-29 → FR-016
- If indexing a single file fails, the pipeline does not stop; the error is recorded (file path, parser, error message, timestamp) and the file is marked partially indexed or failed. (§9.3)

## Documentation indexing (§6.2)

# processed: 2026-06-29 → FR-003
- The system indexes README, Markdown documents, ADRs, API documentation, OpenAPI specs, SQL migrations, code comments, package-level documentation, and internal technical notes. (§6.2)

## Code indexing — two levels (§6.3, §10)

# processed: 2026-06-29 → FR-004
- Level 1: code is split into text chunks and indexed as text. (§6.3)
# processed: 2026-06-29 → FR-005
- Level 2: for supported languages the system extracts structural elements — packages, classes, structs, interfaces, functions, methods, imports, dependencies, SQL queries, config usage, public API handlers, background workers, database repositories. (§6.3)
# processed: 2026-06-29 → FR-005 (language constraint)
- Mandatory first-stage language support: Go, Java, SQL, Markdown. (§6.3, §19)

## Chunking strategy (§10)

# processed: 2026-06-29 → FR-003 (Markdown), FR-005 (Go, Java, SQL)
- Markdown is chunked by sections (heading levels 1–3, code blocks, tables); each chunk preserves its heading path (e.g. `README.md > Getting Started > Database Setup`). (§10.1)
# processed: 2026-06-29 → FR-005 (Go AST chunking)
- Go is chunked by AST elements (package, imports, const block, var block, type, interface, struct, function, method); each chunk stores package name, symbol name, receiver name, start/end line, imports, and related symbols where possible. (§10.2)
# processed: 2026-06-29 → FR-005 (Java chunking)
- Java is chunked by package, class, interface, enum, method, constructor, annotations, imports; for Spring projects it additionally identifies controller, service, repository, configuration, scheduled job, event listener. (§10.3)
# processed: 2026-06-29 → FR-005 (SQL chunking)
- SQL is chunked by migration file, CREATE TABLE, ALTER TABLE, CREATE INDEX, constraints, views, functions, triggers; each SQL chunk stores table name, operation type, migration order, file path, and line range. (§10.4)

## Embeddings (§11)

# processed: 2026-06-29 → FR-017, AGG-003 (Chunk + Embedding metadata)
- An embedding is created for each chunk and stored with model name, model version, chunk id, project id, snapshot id, and created_at. (§11.1)
# processed: 2026-06-29 → FR-017, NFR-006, POL-004
- An embedding is not regenerated when a chunk's content_hash is unchanged. (§11.2, §18.3)
# processed: 2026-06-29 → FR-017 (future capability note, not MVP)
- For MVP a single embedding model may serve all content types; separate embedding strategies (documentation/code/SQL/issue) are a future capability. (§11.3)

## Retrieval pipeline (§12)

# processed: 2026-06-29 → FR-011, FR-012, FR-013, FR-019
- On a user question the system runs: normalize question, detect intent, generate search query, run vector search, run keyword search, merge results, apply filters, rerank, select final context, pass context to LLM, generate answer with citations. (§12.1)
# processed: 2026-06-29 → FR-011 (vector search)
- Vector search finds semantically similar chunks, not only exact phrases. (§12.2)
# processed: 2026-06-29 → FR-011 (keyword search)
- Keyword search handles exact technical matches: function names, table names, error codes, config keys, package names, class names, SQL identifiers. (§12.3)
# processed: 2026-06-29 → FR-011 (hybrid scoring formula)
- The system combines vector and keyword results (hybrid search); a recommended default scoring is `final_score = vector_score*0.6 + keyword_score*0.4`, with higher keyword weight for queries containing exact identifiers. (§12.4)
# processed: 2026-06-29 → FR-019 (retrieval filters)
- Retrieval filters are applied by project_id, branch, permissions, file type, language, and freshness. (§12.1)
# processed: 2026-06-29 → FR-012 (reranking signals)
- Reranking considers question relevance, chunk freshness, file type, proximity between chunks, presence of symbol metadata, documentation quality, and file reference frequency. (§12.5)
# processed: 2026-06-29 → FR-013 (context assembly)
- Context assembly includes top relevant chunks, neighboring chunks when needed, metadata, file path, line range, symbol name, and snapshot commit hash; the system must not pass the whole project to the LLM. (§12.6)

## Answer generation & citations (§13)

# processed: 2026-06-29 → FR-006, FR-007, FR-008
- Answers must address the user's question, cite sources, separate facts from reasoning, avoid fabricating details, state when data is insufficient, and propose follow-up questions or next steps. (§13.1)
# processed: 2026-06-29 → FR-007 (answer format)
- Recommended answer format for technical questions: Summary, Evidence, Detailed explanation, Risks/gaps, Recommended next steps. (§13.2)
# processed: 2026-06-29 → FR-006, TERM-014 (Citation)
- Each important statement carries a citation including file path, start line, end line, symbol name (if any), and commit hash or snapshot id. (§13.3)
# processed: 2026-06-29 → FR-008, INV-010
- When evidence is insufficient the system explicitly says so and does not invent unconfirmed architecture. (§13.4, §22)

## Architecture-risk search (§6.5)

# processed: 2026-06-29 → FR-009
- For a module-risk question the system finds related files/docs/dependencies, identifies key components, checks for presence of tests, docs, ADRs, migrations, error handling, retries, idempotency, observability, and ownership boundaries, and produces a list of risks each with cited evidence. (§6.5)

## Onboarding mode (§6.6)

# processed: 2026-06-29 → FR-010
- For an onboarding request the system finds entry points, README/setup docs/docker-compose/Makefile, and main services/modules, then produces a step-by-step plan (how to run, what to read, which directories and business processes to study, what to ask the team). (§6.6)

## Agent memory (§14)

# processed: 2026-06-29 → FR-022, AGG-005, TERM-016
- Long-term memory stores stable project knowledge across sessions: architecture decisions, project conventions, business rules, glossary, known risks. (§14.1, §14.2)
# processed: 2026-06-29 → FR-023, TERM-017
- Short-term memory holds context within the current conversation. (§14.2)
# processed: 2026-06-29 → FR-022, INV-011, INV-012
- Memory is saved only when there is source confirmation, high confidence, future usefulness, and the information is not temporary or incidental — the agent must not auto-save arbitrary conclusions. (§14.3)
# processed: 2026-06-29 → FR-022, INV-012 (memory_type enum)
- agent_memory entries carry a memory_type (e.g. architecture_decision, business_rule, known_risk, glossary_term, project_convention, user_preference), content, source, and confidence. (§8.1, §14)

## Permissions & security (§15)

# processed: 2026-06-29 → FR-019, DEC-002, DEC-003
- Users see only projects they have access to; all retrieval is filtered by user_id, project_id, organization_id, and role. (§15.1, §12.1)
# processed: 2026-06-29 → FR-018, INV-008
- The system detects and excludes secrets from indexing (API keys, private keys, passwords, tokens, secrets, .env files, certificates). (§15.2)
# processed: 2026-06-29 → FR-018, POL-003, EVT-010
- On detecting a secret the system must not send it to the embedding model, must not store it in chunks, must raise a security warning, and must show the file path without revealing the secret. (§15.2)
# processed: 2026-06-29 → FR-020, CON-005
- The system supports LLM data-policy settings: allow external LLM provider, deny external LLM provider, use self-hosted model, and mask sensitive data before sending to the LLM. (§15.3)

## Evaluation (§16)

# processed: 2026-06-29 → FR-021, AGG-006, INV-014
- Each project can have a dataset of test questions with expected sources and expected answer facts. (§16.2)
# processed: 2026-06-29 → FR-021, EVT-019
- Evaluation can be run automatically and reports retrieval precision, retrieval recall, answer groundedness, citation accuracy, hallucination rate, no-answer accuracy, latency, indexing time, and embedding cost. (§16.1, §16.3)
# processed: 2026-06-29 → FR-021 (AC-063, INV-013)
- Acceptance: at least 30 evaluation questions for a test project, each with expected sources, runnable automatically, exposing retrieval precision and citation accuracy. (§21.4)

## Observability (§17)

# processed: 2026-06-29 → FR-024, NFR-009
- The system logs ingestion runs, failed files, chunk count, embedding count, retrieval queries, top retrieved chunks, reranked chunks, final context, LLM model, token usage, latency, and errors. (§17)
# processed: 2026-06-29 → FR-024, NFR-009
- The system exposes metrics: average retrieval latency, average answer latency, indexing duration, embedding generation duration, failed indexing count, average chunks per project, average cost per question. (§17)

## Non-functional — performance (§18.1)

# processed: 2026-06-29 → NFR-001
- A project up to 100,000 lines of code must index in no more than 15 minutes. (§18.1, §21.1)
# processed: 2026-06-29 → NFR-002
- A normal question must receive an answer within 10 seconds. (§18.1)
# processed: 2026-06-29 → NFR-003
- Retrieval must complete within 1 second. (§18.1)
# processed: 2026-06-29 → NFR-004
- Reranking must complete within 2 seconds. (§18.1)

## Non-functional — scalability (§18.2)

# processed: 2026-06-29 → NFR-008
- Support multiple projects per user and multiple users per organization. (§18.2)
# processed: 2026-06-29 → NFR-008, FR-015
- Support background indexing, incremental indexing, parallel embedding generation, and horizontal scaling of workers. (§18.2)

## Non-functional — reliability (§18.3)

# processed: 2026-06-29 → NFR-006, INV-007, POL-004
- Indexing must be idempotent: re-running the pipeline on the same commit hash must not create duplicate chunks or embeddings. (§18.3)

## Non-functional — maintainability (§18.4)

# processed: 2026-06-29 → NFR-007
- Code is split into bounded contexts: project management, ingestion, parsing, chunking, embeddings, retrieval, generation, memory, evaluation. (§18.4)

## Constraints — stack (§7.2)

# processed: 2026-06-29 → CON-001
- Backend stack constraint: Go; PostgreSQL with pgvector; Redis; NATS or PostgreSQL outbox for background jobs. (§7.2)
# processed: 2026-06-29 → CON-002, DEC-004
- AI stack constraint: OpenAI/Anthropic-compatible LLM provider; an embedding model; an optional reranker model. (§7.2)
# processed: 2026-06-29 → CON-003
- Frontend stack constraint: React/Vue with Monaco code viewer, Markdown renderer, source-citation viewer. (§7.2)
# processed: 2026-06-29 → CON-004
- Infrastructure constraint: Docker Compose for local development (Kubernetes later); optional S3-compatible storage for repository snapshots. (§7.2)

## Constraints — data policy (§15.3)

# processed: 2026-06-29 → CON-005
- The system must support disabling external LLM providers and masking sensitive data before any LLM call. (§15.3)

## Constraints — out of scope for MVP (§20)

# processed: 2026-06-29 → CON-006
- No automatic code-modification agent. (§20)
# processed: 2026-06-29 → CON-006
- No pull request creation. (§20)
# processed: 2026-06-29 → CON-006
- No full static analysis. (§20)
# processed: 2026-06-29 → CON-006
- No full dependency-graph visualization. (§20)
# processed: 2026-06-29 → CON-006 (noted in EXT section as out-of-scope)
- No Jira/Confluence/Slack integrations. (§20)
# processed: 2026-06-29 → CON-002, CON-006
- No self-hosted LLM. (§20)
# processed: 2026-06-29 → CON-006, DEC-002
- No multi-tenant enterprise RBAC. (§20)
# processed: 2026-06-29 → CON-006
- No fine-tuning. (§20)
# processed: 2026-06-29 → CON-006
- No automatic architecture-diagram generation. (§20)
# processed: 2026-06-29 → CON-006
- No production-grade billing. (§20)

## Acceptance-style notes (§21, §25)

# processed: 2026-06-29 → FR-001, FR-014, FR-015, FR-018 (acceptance criteria)
- Indexing acceptance: connect a Git repo, index at least 100k LOC, create chunks with file path and line ranges, create embeddings, skip secrets, and reindex changed files without a full rebuild. (§21.1)
# processed: 2026-06-29 → FR-011, FR-012, FR-013 (acceptance criteria)
- Retrieval acceptance: find relevant chunks for a semantic question, find exact symbols via keyword search, merge vector and keyword results, apply reranking, and return final context for the LLM. (§21.2)
# processed: 2026-06-29 → FR-006, FR-007, FR-008 (acceptance criteria)
- Answer acceptance: answer cites sources, makes no unconfirmed claims, states when data is insufficient, separates evidence from reasoning, and is useful for an engineering decision. (§21.3)
# processed: 2026-06-29 → FR-001, FR-006, FR-008, FR-014, FR-021, FR-025 (Definition of Done)
- Definition of done (MVP): a user can connect a real backend repo, index it, ask architecture/code questions, receive grounded cited answers, see which files were used as evidence, detect when the system lacks information, reindex after changes, and run a small evaluation set to see quality metrics. (§25)
