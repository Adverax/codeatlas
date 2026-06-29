# CARD-002: Auth & identity / JWT gateway

**Status:** ready
**Priority:** P1
**Category:** enabler
**Estimate:** 2d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/002-auth-jwt-gateway
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-1
**Depends on:** CARD-001
**Review score:** —
**Started:** —
**Closed:** —
**Actual:** —
**Merge commit:** —
**Blocked by:** —

## What to implement

Implement the Auth & Identity / JWT Gateway in `internal/platform/auth/**.go` (COMP-005). This is the security perimeter for the entire system: every inbound HTTP request must pass through the gateway middleware before reaching any context handler.

JWT issue and validation: sign tokens with a configurable secret (RS256 preferred), validate expiry and signature, and extract `user_id`, `project_id`, `organization_id`, and `role` claims. Inject these as a typed principal into the request context so downstream handlers never parse raw headers (ADR-0012).

Organization-as-attribute model (ADR-0002): `organization_id` is a claim attribute, not a separate auth layer. The role enum is `{owner, member, viewer}` stored on the membership relation (ADR-0003). The gateway must enforce: 401 for missing/invalid token, 403 for valid token with insufficient role, and must propagate the principal to all context middleware chains.

Write gateway middleware that wraps the HTTP mux (or individual route groups). Ensure the 401/403 paths return structured JSON error bodies consistent with the API error contract. No framework lock-in — standard `net/http` or a thin router is preferred per the Go idiom.

## Acceptance criteria

### FR-019

**AC-055**
- Given: user U who is a member of projects P1 and P2 (not P3)
- When: U submits a question targeting project P1
- Then: only Chunks from P1 are candidates for retrieval; no Chunk from P2 or P3 appears in the retrieved set
- Test: `TestRetrieval_FiltersToAuthorizedProject`

**AC-056**
- Given: user U who has no membership in project P3
- When: U submits a question targeting project P3
- Then: returns 403; no retrieval executed against P3's chunks
- Test: `TestRetrieval_DeniesAccessToUnauthorizedProject`

**AC-057**
- Given: an API request with no authentication token
- When: SubmitQuestion is called
- Then: returns 401 before any retrieval is performed
- Test: `TestRetrieval_RejectsUnauthenticatedRequest`

### NFR-005 (no-leak baseline)

**AC-081**
- Given: a repository where 5 files contain various secret types
- When: a full IngestionJob runs and completes
- Then: 0 chunks in the database contain any secret value from those files; 0 calls to EXT-002 or EXT-003 include secret values in their payloads
- Test: `TestSecurity_NoSecretInChunksOrLLMPayloads`

## Architecture context

- **FR:** FR-019
- **NFR:** NFR-005
- **ADR:** ADR-0012, ADR-0002, ADR-0003
- **Components:** COMP-005 — Auth & Identity / JWT Gateway
- **Trace:** meta/architecture/trace.yml

## Worktree notes

—
