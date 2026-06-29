# ADR-0001: Git-host integration scope

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

codeatlas must connect to a remote Git repository given a URL and an access credential
(FR-001). Two integration strategies exist: target GitHub exclusively in the MVP using
the GitHub REST API for repository metadata (default branch, language list, topic tags),
or implement a generic git-clone interface that accepts any remote URL and derives all
metadata from repository content. The MVP vision explicitly names GitHub as the first
supported host (FR-001, AC-001). The technical stack is constrained to Go with HTTPS
token-based auth as the simplest credential model (CON-001). EXT-001 is referenced as
the Git host provider in both the Project Management context (CTX-001, at
ConnectRepository time) and the Ingestion context (CTX-002, at clone/fetch time). Two
events (EVT-002 — RepositoryConnected) and one command (CMD-002 — ConnectRepository)
cross the CTX-001→EXT-001 anticorruption layer, making the integration surface
well-defined. SSH credential management, multi-host federation, and per-host webhook
integration are all out of scope for MVP (CON-006).

## Decision

We will implement GitHub-specific integration for MVP — GitHub URL format, personal
access token (PAT) authentication, and the GitHub REST API for repository metadata —
while placing the clone and fetch operations behind a `GitHostProvider` port so that
additional hosts (GitLab, Bitbucket, Gitea) can be added later as adapters without
touching ingestion business logic. This satisfies FR-001 (the stated MVP target is
GitHub-hosted repositories via URL and token) while honouring CON-001's HTTPS token
model and keeping the extension path open through the port abstraction. The GitHub REST
API provides structured metadata (default branch, detected languages) that cannot be
inferred from repository content alone within the MVP's time budget.

## Alternatives considered

### generic_git_clone

Implement a generic `git clone <url>` interface with HTTPS/SSH credential injection.
No host-specific API calls; all metadata inferred from repository file content (e.g.,
language detection by file extension). This would work with any Git host from day one
and presents a simpler integration contract. It was rejected because: (1) SSH credential
management adds implementation complexity that is not justified by the MVP scope;
(2) language and metadata detection from file content is less reliable than the GitHub
REST API's structured response; (3) the generic interface makes it harder to add
GitHub-specific features later (webhooks, PR comment integration, topics), and
(4) the MVP has an explicitly stated GitHub target (FR-001), so the broader surface
buys no immediate value at material extra cost.

## Consequences

### Positive

- Fastest path to a working MVP: GitHub URL + PAT is the most common developer
  credential pattern and requires no additional OAuth setup.
- GitHub REST API provides authoritative, structured repository metadata (default
  branch, detected languages, visibility) without file-scanning heuristics.
- The `GitHostProvider` port makes future host adapters a purely additive change:
  new hosts do not require modifications to ingestion domain logic.
- The anticorruption layer in CTX-001 and CTX-002 translates GitHub HTTP error codes
  (404, 503) to domain errors (repository_not_found, git_host_unavailable), keeping
  the domain model host-agnostic from day one.

### Negative

- Only GitHub-hosted repositories are supported in MVP; users with GitLab, Bitbucket,
  or self-hosted Gitea repositories are excluded until an adapter is written.
- Each new Git host requires a separate adapter implementation, integration tests,
  and credential-handling logic.
- If GitHub changes its REST API contract, the metadata-fetching adapter must be
  updated; a generic git-clone approach would be immune to such changes.

### Neutral

- The `GitHostProvider` port must be defined in a shared contracts package visible to
  both CTX-001 and CTX-002 without creating a direct cross-context import.
- PAT scope requirements (read access to repository contents) must be documented for
  end users who generate tokens.
- A future OAuth flow (tracked as a potential ADR-0012 concern) could reuse the
  `GitHostProvider` port for token acquisition without altering the integration scope
  chosen here.

## References

- DEC-001 (resolved by this ADR)
- CTX-001, CTX-002 (contexts that hold the EXT-001 anticorruption layers)
- EXT-001 (Git host provider external dependency)
- EVT-002, CMD-002 (events and commands crossing the CTX-001→EXT-001 boundary)
- FR-001 (functional requirement driving GitHub as the MVP target)
- CON-001 (backend stack constraint: Go, HTTPS)
- CON-006 (MVP out-of-scope items: SSH, multi-host federation)
- ADR-0012 (future: OAuth/auth reuse — not yet written)

## History

- 2026-06-29: Created — GitHub-specific integration chosen with a `GitHostProvider`
  port to keep non-GitHub hosts addable post-MVP.
