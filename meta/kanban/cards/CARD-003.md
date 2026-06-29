# CARD-003: Project Management context

**Status:** ready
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
**Review score:** —
**Started:** —
**Closed:** —
**Actual:** —
**Merge commit:** —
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

—
