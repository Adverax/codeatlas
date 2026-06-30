# CARD-011: LLM data policy (allow/deny/mask)

**Status:** done
**Priority:** P2
**Category:** compliance
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/011-llm-data-policy
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-2
**Depends on:** CARD-007
**Review score:** 9.0
**Started:** 2026-06-30T12:08:00Z
**Closed:** 2026-06-30T12:21:11Z
**Actual:** 0.0d
**Merge commit:** d0a5b57
**Blocked by:** —

## What to implement

Enforce the per-project LLM data policy (FR-020) at the point of the LLM call in the Answer Generator / LLM ACL (`internal/retrieval/generation/**.go`, COMP-021), reading the policy from the Project Config Service (`internal/projectmanagement/config/**.go`, COMP-004).

Three policy modes must be enforced before any data is sent to EXT-002:

1. **`allow_external_llm`** — default; LLM call proceeds normally.
2. **`deny_external_llm`** — short-circuit: block the LLM call before any prompt is assembled, return 503 with `llm_policy_denied` (AC-058). No assembled context, no chunk data, and no user question must reach EXT-002.
3. **`mask_sensitive_data`** — apply the same gitleaks-style secret ruleset used by the Secret Scanner (ADR-0014) to the fully assembled prompt. Any match is replaced with a placeholder (e.g. `[REDACTED_API_KEY]`) before the prompt is sent to EXT-002 (ADR-0017). The masking pass must not alter the structural layout of the prompt (Facts/Reasoning/Assumptions sections must still be present).

The `deny_external_llm` check must happen before context assembly and embedding calls to avoid unnecessary work (cost and latency). The `mask_sensitive_data` pass runs after context assembly but before the EXT-002 API call.

Policy changes (via `ConfigureLLMDataPolicy`) must only be permitted for users with the `owner` role or above (AC-060). Validate the policy enum on input (AC-059).

## Acceptance criteria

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

### NFR-005

**AC-081**
- Given: a repository where 5 files contain various secret types
- When: a full IngestionJob runs and completes
- Then: 0 chunks in the database contain any secret value from those files; 0 calls to EXT-002 or EXT-003 include secret values in their payloads
- Test: `TestSecurity_NoSecretInChunksOrLLMPayloads`

## Architecture context

- **FR:** FR-020
- **NFR:** NFR-005
- **ADR:** ADR-0017
- **Components:** COMP-004 — Project Configuration Service, COMP-021 — Answer Generator / LLM ACL
- **Trace:** meta/architecture/trace.yml

## Worktree notes

### Audit: already done vs added by this card

CARD-011's production behavior was **already fully implemented** by CARD-003 (storage +
validation) and CARD-007 (enforcement). This card adds the missing **test proof** of the
storage -> enforcement link and a small refactor to make that link testable.

Already present (CARD-003 / CARD-007):
- **Storage + validation (CARD-003)** — `internal/projectmanagement/config/policy.go`
  (the `{allow_external_llm, deny_external_llm, mask_sensitive_data}` enum, `ParseLLMDataPolicy`),
  `service.go ConfigureLLMDataPolicy` (AC-059 invalid -> 422 `invalid_policy_value`, AC-060
  non-admin -> 403, `LLMDataPolicyConfigured` not emitted). Tests:
  `TestLLMDataPolicy_RejectsInvalidPolicyValue`, `TestLLMDataPolicy_DeniesNonAdminUser`,
  `TestLLMDataPolicy_OwnerCanConfigure` (projectmanagement/httpapi).
- **Enforcement at the EXT-002 boundary (CARD-007)** — `internal/retrieval/generation/generator.go`:
  deny short-circuits to `PolicyDeniedError` before any provider call; mask redacts the
  assembled prompt via `internal/platform/secretmask`; allow sends raw. Tests:
  `TestGenerate_DenyPolicyShortCircuits`, `TestGenerate_MaskPolicyRedactsBeforeSend`,
  `TestGenerate_AllowPolicySendsRaw`, `TestGenerate_PolicyErrorSurfaces`.
- **HTTP mapping** — `internal/retrieval/httpapi/handlers.go` maps `PolicyDeniedError` -> 503
  `llm_policy_denied`. Test: `TestSubmitQuestion_PolicyDenied`.
- **Wiring** — `app/server/server.go policyAdapter` already loaded the project's STORED policy
  via `PgRepository.GetLLMDataPolicy` and adapted it to `generation.DataPolicy` (fail-closed to
  deny on read error / unknown value). So the storage -> enforcement path was real, not stubbed.
- **NFR-005 / AC-081** — `TestSecurity_NoSecretInChunksOrLLMPayloads` (ingestion/job) already
  proves no secret reaches chunks/EXT-002/EXT-003.

Added by this card:
- `app/server/server.go` — narrowed `policyAdapter.repo` from the concrete
  `*projectmanagement.PgRepository` to a minimal `llmPolicyReader` read port
  (`GetLLMDataPolicy` only). `*PgRepository` still satisfies it; no behavior change. This makes
  the storage -> enforcement link testable without a database.
- `app/server/policy_e2e_test.go` — **end-to-end tests** driving the REAL
  `policyAdapter` -> real `generation.Generator` chain (only DB and LLM faked):
  `TestLLMDataPolicy_StoredPolicyDrivesEnforcement` proves each STORED enum value behaves
  correctly (allow -> secret sent raw + 1 EXT-002 call; deny -> `PolicyDeniedError` + 0 calls
  (AC-058); mask -> secret redacted, prompt structure preserved, 1 call);
  `TestLLMDataPolicy_StoreErrorFailsClosed` proves a policy read error never reaches EXT-002;
  `TestPolicyAdapter_MapsStoredEnumToGenerationPolicy` covers the enum mapping incl. fail-closed
  default.

**Conclusion:** CARD-011 was functionally satisfied by existing code; this card closes it with the
end-to-end storage->enforcement tests plus a small testability refactor of the adapter port.

Gates: `go build ./...` + `go build -tags=integration ./...` OK; `go vet ./...` clean;
`go test ./...` (incl. `-race`) green without infra; `make archcheck` OK (only the sanctioned
platform/observability cross-imports).

---

### Review cycle (kanban)

- **Build gate:** `go build` (+integration) + `go test` + `go vet` + `make archcheck` PASSED.
- **Audit finding:** CARD-011's production behavior was ALREADY implemented — storage+validation by CARD-003 (AC-059/060), enforcement by CARD-007 (deny short-circuit/mask-redact/allow, AC-058), policyAdapter end-to-end wiring in app/server. This card closes it with end-to-end storage→enforcement tests + a testability port refactor (llmPolicyReader).
- **Review 1/1 — 9.0** — crit 0, imp 0. E2E tests genuine (real Generator+policyAdapter, only DB/LLM faked): deny → 0 EXT-002 calls (counter), mask → secret ABSENT from captured payload, store-error → fail-closed. Port refactor behavior-preserving.
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-058/059/060 + the new storage→enforcement e2e tests green (13 named tests across CARD-003/007/011).
- **Deferred minor (follow-up):** the mask-test structure assertion is satisfied by the unmasked system prompt — strengthen to assert a user-message-only non-secret token survives masking.
