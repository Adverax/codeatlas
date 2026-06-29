# User Stories — codeatlas

A growing ledger of user stories (US-XXX). Sources reference section numbers in `docs/requirements.ru.md`.

### US-001 — Connect a Git repository to a project
As a Tech Lead/Architect, I want to create a project and connect a Git repository via URL/token, so that the system can index its code and documentation.
Source: §6.1, §19 of requirements.ru.md

### US-002 — Exclude irrelevant files from indexing
As a Senior/Middle Developer, I want the system to skip irrelevant directories and files (.git, node_modules, vendor, build artifacts, binaries, generated files), so that the index stays clean and focused on meaningful content.
Source: §6.1 of requirements.ru.md

### US-003 — Index project documentation
As a New Developer, I want READMEs, Markdown docs, ADRs, API/OpenAPI specs, SQL migrations, code comments, and internal notes to be indexed, so that I can ask questions about the project's documentation.
Source: §6.2 of requirements.ru.md

### US-004 — Index code as text chunks
As a Senior/Middle Developer, I want code to be split into text chunks and indexed, so that I can find relevant code even in languages without structural support.
Source: §6.3 (Level 1), §10 of requirements.ru.md

### US-005 — AST-aware code indexing with symbol metadata
As a Senior/Middle Developer, I want supported languages (Go, Java, SQL, Markdown) to be parsed into structural elements (packages, types, interfaces, functions, methods, imports, SQL queries, handlers, workers, repositories) with symbol metadata, so that code questions return precise, structure-aware results.
Source: §6.3 (Level 2), §10.2–§10.4 of requirements.ru.md

### US-006 — Ask a question and get a cited answer
As a Senior/Middle Developer, I want to ask a natural-language question and receive a grounded answer with citations (file, line range, document, commit hash, last-indexed date), so that I can trust and verify the response.
Source: §6.4, §13 of requirements.ru.md

### US-007 — See facts, reasoning, and assumptions separated
As a Tech Lead/Architect, I want answers to clearly separate facts found in the project from the agent's reasoning and from assumptions made under insufficient data, so that I can judge how much to rely on each part.
Source: §6.4, §13.1, §13.4 of requirements.ru.md

### US-008 — Be told when evidence is insufficient
As a Senior/Middle Developer, I want the system to explicitly say when it cannot confirm an answer from indexed sources instead of inventing details, so that I am not misled.
Source: §13.4, §22 of requirements.ru.md

### US-009 — Search for architectural risks in a module
As a Tech Lead/Architect, I want to ask about risks in a module and get a list of risks (missing tests, docs, ADRs, migrations, error handling, retries, idempotency, observability, ownership boundaries) each backed by evidence, so that I can prioritize remediation.
Source: §6.5 of requirements.ru.md

### US-010 — Generate an onboarding plan
As a New Developer, I want to request an onboarding plan and receive a step-by-step guide (how to run the project, what docs to read, which directories to study, which business processes to understand, what to ask the team), so that I can become productive on day one.
Source: §6.6 of requirements.ru.md

### US-011 — Hybrid search combining semantic and keyword results
As a Senior/Middle Developer, I want the system to combine vector (semantic) search with keyword search for exact identifiers, so that both conceptual questions and exact symbol/table/config lookups return relevant chunks.
Source: §12.2–§12.4 of requirements.ru.md

### US-012 — Reranking of retrieved results
As a Senior/Middle Developer, I want retrieved chunks to be reranked by relevance, freshness, file type, proximity, symbol metadata, doc quality, and reference frequency, so that the most useful context reaches the LLM.
Source: §12.5 of requirements.ru.md

### US-013 — Filtered context assembly
As a Senior/Middle Developer, I want the system to assemble a focused final context (top chunks plus needed neighbors and metadata) rather than dumping the whole project into the LLM, so that answers stay accurate and efficient.
Source: §12.6 of requirements.ru.md

### US-014 — Incremental reindexing on repository changes
As a Tech Lead/Architect, I want only changed files to be reindexed when the repository changes (by new commit hash and recomputed content hash), with stale chunks removed and a new snapshot saved, so that the knowledge base stays fresh without full rebuilds.
Source: §9.2, §19 of requirements.ru.md

### US-015 — Background indexing by a worker
As a background worker (system actor), I want to run the ingestion pipeline (clone, detect, parse, chunk, embed, store, build keyword index, mark snapshot indexed) asynchronously, so that users can connect large repositories without blocking.
Source: §9.1, §18.2 of requirements.ru.md

### US-016 — Resilient indexing that survives per-file failures
As a background worker (system actor), I want a failed file not to stop the whole pipeline but to be logged (path, parser, error, timestamp) and marked partially indexed or failed, so that indexing completes despite individual problem files.
Source: §9.3 of requirements.ru.md

### US-017 — Reuse embeddings for unchanged content
As a background worker (system actor), I want to skip regenerating an embedding when a chunk's content hash is unchanged, so that reindexing is fast and cost-efficient.
Source: §11.2 of requirements.ru.md

### US-018 — Detect and exclude secrets from indexing
As a CTO/Engineering Manager, I want the system to detect and exclude secrets (API keys, private keys, passwords, tokens, .env files, certificates) from embeddings and chunks, raise a security warning, and show the file path without revealing the secret, so that sensitive data is never indexed or sent to the LLM.
Source: §15.2 of requirements.ru.md

### US-019 — Permission-filtered retrieval
As a CTO/Engineering Manager, I want all retrieval to be filtered by user, project, organization, and role so that users only see projects and content they are authorized to access.
Source: §15.1, §12.1 of requirements.ru.md

### US-020 — Configure LLM data policy
As a CTO/Engineering Manager, I want to configure the LLM data policy (allow/deny external provider, mask sensitive data before sending to the LLM), so that the system complies with our data-handling rules.
Source: §15.3 of requirements.ru.md

### US-021 — Run an evaluation set and see quality metrics
As a Tech Lead/Architect, I want to define a dataset of test questions with expected sources and run evaluation that reports retrieval precision, citation accuracy, groundedness, and hallucination rate, so that I know whether the RAG actually works.
Source: §16, §21.4 of requirements.ru.md

### US-022 — Agent long-term memory of stable project facts
As a Tech Lead/Architect, I want the agent to store stable, source-confirmed project knowledge (architecture decisions, conventions, business rules, glossary, known risks) and reuse it across conversations, so that the agent gets smarter about my project over time.
Source: §14.1, §14.2, §14.3 of requirements.ru.md

### US-023 — Conversation short-term memory
As a Senior/Middle Developer, I want the agent to remember context within the current conversation (e.g. that I was asking about payments), so that follow-up questions stay coherent without me repeating myself.
Source: §14.2 of requirements.ru.md

### US-024 — Observability of indexing and answers
As a CTO/Engineering Manager, I want the system to log and expose metrics for ingestion runs, failed files, chunk/embedding counts, retrieval queries, reranked chunks, final context, LLM/token usage, latency, and cost, so that I can monitor health and debug bad answers.
Source: §17 of requirements.ru.md

### US-025 — View source files used as evidence
As a Senior/Middle Developer, I want to see which files and line ranges were used as evidence for an answer in the UI (with code and Markdown rendering), so that I can quickly verify the claim at the source.
Source: §7.2, §13.3, §25 of requirements.ru.md
