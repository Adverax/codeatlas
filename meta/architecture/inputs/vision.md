# Vision — codeatlas (Repository Intelligence RAG Agent)

## Purpose

codeatlas is a Repository Intelligence RAG Agent: a system that analyzes a software project from its repository, documentation, ADRs, README files, tickets, and other technical artifacts. The AI agent answers questions about the project not "from memory" but on the basis of context retrieved from the connected sources. Every significant answer cites the concrete files, line ranges, documents, or tickets that justify the conclusion. A user connects a repository and the project's documents; the system indexes the content, builds a searchable knowledge base, and lets users ask questions such as "Where is authorization implemented?", "Which services are responsible for reconciliation?", "What architectural risks exist in the payments module?", "Why was PostgreSQL chosen over MongoDB?", or "What should a new developer read on day one?". The system finds relevant fragments, assembles context, passes it to an LLM, and produces a grounded, reasoned answer.

## Business goals

- Reduce the time it takes a developer to onboard onto a new project.
- Reduce the team's dependence on verbal explanations.
- Help a Tech Lead / Architect quickly obtain a map of the project.
- Surface risk areas: stale documentation, non-obvious dependencies, complex modules, duplicated logic.
- Provide a foundation for a future AI code-review and AI architecture assistant.

## Technical goals

- Build a RAG pipeline for code and technical documentation.
- Implement ingestion from a Git repository.
- Implement chunking for Markdown, Go, Java, SQL, and plain text.
- Store embeddings in a vector store.
- Support hybrid search: vector search + keyword search.
- Support reranking of retrieved results.
- Produce answers with citations.
- Respect the user's access permissions.
- Support reindexing when the repository changes.
- Add an evaluation set to verify answer quality.

## Target users / personas

- **Tech Lead / Architect** — uses the system to understand project structure, find risks, and verify architectural decisions.
- **Senior / Middle Developer** — uses the system to quickly locate the code, dependencies, and business logic they need.
- **New developer on the team** — uses the system as an onboarding assistant.
- **CTO / Engineering Manager** — uses the system to assess the technical health of a project.

## Key principles the system must demonstrate

- RAG is more than vector search; good ingestion matters as much as generation.
- Chunking strategy strongly affects answer quality, and code requires structure-aware (AST) chunking.
- Hybrid search beats vector-only search for engineering projects; reranking improves relevance.
- Citations are mandatory for trust, and the system must clearly distinguish facts from reasoning.
- Freshness matters because repositories change; idempotent indexing prevents duplicated knowledge.
- Permissions must be applied before retrieval.
- The system must be able to say "I do not know" when evidence is insufficient.
- Agent memory is distinct from the RAG knowledge base.
- Evaluation is required to know whether the RAG actually works, and observability is necessary to debug bad answers.

## MVP scope

- Manual connection of a GitHub repository via URL/token.
- Indexing of Go, Java, SQL, and Markdown.
- PostgreSQL + pgvector as the store.
- Text + AST-aware chunking for Go; basic chunking for Java and SQL.
- Hybrid search and reranking.
- Chat UI.
- Answers with citations.
- Basic security filtering for secrets.
- Manually authored evaluation dataset.
- Incremental reindexing by content hash.

## Out of scope (for MVP)

- Automatic code-modification agent.
- Pull request creation.
- Full static analysis.
- Full dependency-graph visualization.
- Jira / Confluence / Slack integrations.
- Self-hosted LLM.
- Multi-tenant enterprise RBAC.
- Fine-tuning.
- Automatic architecture-diagram generation.
- Production-grade billing.

## Recommended stack for MVP (*current assumption*)

- **Backend:** Go; PostgreSQL with pgvector; Redis; NATS or a PostgreSQL outbox for background jobs.
- **AI:** OpenAI / Anthropic-compatible LLM provider; an embedding model; an optional reranker model.
- **Frontend:** React / Vue UI, with a Monaco code viewer, Markdown renderer, and source-citation viewer.
- **Infrastructure:** Docker Compose for local development (Kubernetes later); optional S3-compatible storage for repository snapshots.
