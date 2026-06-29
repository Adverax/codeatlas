# CARD-003: Project Management context

**Status:** done
**Priority:** P1
**Category:** feature
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/003-project-management
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-1
**Depends on:** CARD-001, CARD-002
**Review score:** 9.0
**Started:** 2026-06-29T12:22:57Z
**Closed:** 2026-06-29T13:18:44Z
**Actual:** 0.1d
**Merge commit:** a009222
**Blocked by:** —

## What to implement

Implement the Project Management bounded context (CTX-001). The core aggregates are `Project` and `RepositoryConnection`, living in `internal/projectmanagement/project/**.go` (COMP-001) and `internal/projectmanagement/repository/**.go` (COMP-002).

`CreateProject` command creates a project with a name and organization; `ConnectRepository` attaches a Git repository URL and personal access token (PAT). The PAT must be stored encrypted at rest — never in plaintext. Both aggregates must enforce the invariants: a project must have a non-empty `repository_url` before ingestion can start (INV-002), and project status reverts to `pending` if the completed IngestionJob is removed (INV-001). Implement ADR-0001 aggregate boundaries strictly.

The Git Host ACL (`internal/projectmanagement/githost/**.go`, COMP-003) is an anti-corruption layer over EXT-001 (GitHub). It validates repository accessibility (URL + PAT) before `RepositoryConnected` is emitted. Return structured errors for 404 (repository_not_found) and timeouts (git_host_unavailable).

Project Config Service (`internal/projectmanagement/config/**.go`, COMP-004) stores per-project exclusion rules and the LLM data policy setting. Exclusion rules must be validated for syntactic correctness before persistence. The LLM data policy enum is `{allow_external_llm, deny_external_llm, mask_sensitive_data}`.

On successful `ConnectRepository`, publish `RepositoryConnected` and `ReindexTriggered` events via the outbox (ADR-0011, ADR-0006). The Project Event Publisher (`internal/projectmanagement/events/**.go`, COMP-006) wraps the outbox write in the same DB transaction as the aggregate state change.

## Acceptance criteria

### FR-001

**AC-001**
- Given: a valid GitHub repository URL and a personal access token with read scope
- When: an authenticated Tech Lead submits CreateProject + ConnectRepository
- Then: returns 201, ProjectCreated and RepositoryConnected events emitted, IngestionJob starts automatically (POL-001)
- Test: `TestCreateProject_ConnectsRepoAndStartsIngestion`

**AC-002**
- Given: a repository URL that returns HTTP 404 from the Git host
- When: an authenticated Tech Lead submits ConnectRepository
- Then: returns 422 with error code "repository_not_found", no RepositoryConnected emitted
- Test: `TestConnectRepository_RejectsInvalidURL`

**AC-003**
- Given: the Git host provider (EXT-001) is unreachable (timeout)
- When: an authenticated Tech Lead submits ConnectRepository
- Then: returns 503 with error code "git_host_unavailable", no IngestionJob started
- Test: `TestConnectRepository_HandlesGitHostTimeout`

**AC-004**
- Given: a user without project-creation permission
- When: they submit CreateProject
- Then: returns 403, no project persisted
- Test: `TestCreateProject_DeniesUnauthorizedUser`

**AC-086**
- Given: a project whose only completed IngestionJob is rolled back or deleted
- When: the project's status is queried
- Then: project status is no longer "indexed" (reverts to "pending" or "failed")
- Test: `TestProject_StatusNotIndexedWithoutCompletedJob`

**AC-087**
- Given: a project with an empty repository_url string
- When: StartIngestion is attempted for that project
- Then: returns 422 with error code "repository_url_required"; IngestionJobStarted not emitted
- Test: `TestProject_IngestionBlockedWhenRepositoryURLEmpty`

### FR-002

**AC-005**
- Given: a project with default exclusion rules and a repository containing node_modules/
- When: an authenticated Tech Lead saves ConfigureExclusionRules with default patterns
- Then: ExclusionRulesConfigured emitted; next IngestionJob skips all files under node_modules/, emitting FileSkipped for each
- Test: `TestConfigureExclusionRules_SkipsNodeModules`

**AC-006**
- Given: an exclusion pattern that is syntactically invalid (e.g. unclosed bracket)
- When: an authenticated Tech Lead submits ConfigureExclusionRules with that pattern
- Then: returns 422, exclusion rules not changed, ExclusionRulesConfigured not emitted
- Test: `TestConfigureExclusionRules_RejectsInvalidPattern`

**AC-007**
- Given: a project where vendor/ is explicitly enabled in exclusion rules
- When: the next IngestionJob runs
- Then: files under vendor/ are indexed, not skipped
- Test: `TestConfigureExclusionRules_VendorOverrideEnablesVendorDir`

### FR-020

**AC-058**
- Given: a project with LLM data policy set to deny_external_llm
- When: SubmitQuestion is submitted for that project
- Then: LLM call is blocked; returns 503 with error code "llm_policy_denied"; no data sent to EXT-002
- Test: `TestLLMDataPolicy_DenyExternalBlocksLLMCall`

**AC-059**
- Given: a ConfigureLLMDataPolicy request with policy_value="invalid_option"
- When: it is submitted
- Then: returns 422 with error code "invalid_policy_value"; policy unchanged
- Test: `TestLLMDataPolicy_RejectsInvalidPolicyValue`

**AC-060**
- Given: a Developer (not CTO/EM) attempting to change the LLM data policy
- When: they submit ConfigureLLMDataPolicy
- Then: returns 403; LLMDataPolicyConfigured not emitted
- Test: `TestLLMDataPolicy_DeniesNonAdminUser`

## Architecture context

- **FR:** FR-001, FR-002, FR-020
- **NFR:** —
- **ADR:** ADR-0001, ADR-0006, ADR-0011
- **Components:** COMP-001 — Project Service, COMP-002 — Repository Connection Manager, COMP-003 — Git Host ACL (Project), COMP-004 — Project Configuration Service, COMP-006 — Project Event Publisher
- **Trace:** meta/architecture/trace.yml

## Worktree notes

### Implementation (golang-pro)

Implemented CTX-001 Project Management under `internal/projectmanagement/`.

**Aggregates & domain**
- `project/` (COMP-001): `Project` aggregate (AGG-001), `Status` lifecycle, INV-001
  (indexed ⇔ valid completed-job witness; `RemoveCompletedJob` reverts — AC-086) and
  INV-002 (`EnsureCanStartIngestion` needs repository_url — AC-087). Property tests for
  both invariants + table-driven validation.
- `repository/` (COMP-002): `Connection` aggregate + AES-256-GCM `Cipher`; PAT encrypted
  at rest, never plaintext (`UnavailableCipher` fails closed when no key).
- `config/` (COMP-004): `ExclusionRules` (glob validation AC-006, `!` override AC-007,
  default node_modules exclusion AC-005) + `LLMDataPolicy` enum (AC-058/059 semantics).

**Port + adapter (ADR-0001)**
- `githost/` (COMP-003): generic `Provider` port + `GitHub` adapter (URL+PAT, REST
  metadata). Timeouts, bounded retries with backoff+jitter, no token logging. Maps
  404/401/403 → `ErrRepositoryNotFound` (AC-002), timeout/5xx → `ErrGitHostUnavailable`
  (AC-003).

**Application + persistence + events**
- Root pkg `Service` (CreateProject/ConnectRepository/ConfigureExclusionRules/
  ConfigureLLMDataPolicy/TriggerReindex); `Repository`/`Tx` unit-of-work ports; pgx
  adapter `PgRepository`.
- `events/` (COMP-006): typed constructors + `Write` that publishes via
  `internal/platform/events.Write` **in the same tx** as the aggregate change
  (ADR-0006/0011). Command→event mapping per events.yml: CreateProject→ProjectCreated,
  ConnectRepository→RepositoryConnected (POL-001), ConfigureExclusionRules→
  ExclusionRulesConfigured, ConfigureLLMDataPolicy→LLMDataPolicyConfigured,
  TriggerReindex→ReindexTriggered (POL-002). Ingestion is NOT called synchronously.

**HTTP (contract-first)**
- OpenAPI spec at `api/openapi.yaml`. Handlers in `httpapi/` mounted on the auth-gated
  `/api/` subtree, wired in `app/server/server.go`. FR-019 enforced via
  `auth.FromContext`/`auth.Authorize`: create requires ≥member (AC-004), project-scoped
  ops require ≥member, LLM policy requires owner/admin (AC-060). ConnectRepository &
  TriggerReindex return 202 (ADR-0006); CreateProject 201.

**Migration**: `internal/platform/migrate/migrations/0003_projects.{up,down}.sql` —
projects, repository_connections (encrypted_token BYTEA), project_exclusion_rules.
Config: `CODEATLAS_PROJECTS_ENCRYPTION_KEY` (hex-32B AES key).

**Tests**: unit + contract tests for all named ACs (AC-001..004, 005..007, 058..060,
086, 087); property tests for INV-001/INV-002; githost table tests (httptest);
integration test (`//go:build integration`) runs migration + persists Project +
asserts ProjectCreated outbox row lands in the same tx.

**Results**: `go build ./...` ✓, `go test ./...` ✓ (unit, no infra), `go vet ./...` ✓,
`make archcheck` ✓ (no cross-context imports). AC-058's full LLM-blocking enforcement is
CARD-011's job (CTX-003); stored policy + semantics covered here.

---

### Review cycle (kanban)

- **Build gate:** `go build` (+ `-tags=integration`) + `go test` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 7.5** — 2 important: repository_url host/scheme not pinned (SSRF for cloning context); no 401 contract test. → fix (host-pin + 401 test + 4 minors).
- **Review 2/3 — 7.5** — cycle-1 resolved; 2 new important: parseGitHubURL accepted userinfo + raw URL stored/emitted (credentials could leak into DB + RepositoryConnected event); 503 encryption_unavailable undocumented/untested. → fix (canonical URL everywhere + reject userinfo + 503 doc/test).
- **Review 3/3 — 9.0** — all resolved, crit 0, imp 0. Canonical https://github.com/{owner}/{repo} stored+emitted at all sites; raw input only feeds validation; cipher fail-closed before external call (proven by test).
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — 12 named tests green (AC-001..004, 005..007, 058..060, 086, 087; INV-001/002 property tests).
- **Deferred minors (follow-up):** lower-case owner/repo in canonical URL (avoid case-drift across connects); add `Cipher.Available() bool` instead of an empty-seal probe; assert canonical-URL persistence against real SQL in the integration-test wave.
- **Deferred (real card):** INV-001 completed-job witness round-trip (MarkIndexed/RemoveCompletedJob persistence) lands with CARD-004 ingestion feedback; AC-058 full LLM-call blocking is CARD-011.
