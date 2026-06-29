# CARD-002: Auth & identity / JWT gateway

**Status:** done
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
**Review score:** 8.5
**Started:** 2026-06-29T11:31:31Z
**Closed:** 2026-06-29T11:49:24Z
**Actual:** 0.1d
**Merge commit:** 5498c86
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

Implemented the Auth & Identity / JWT Gateway (COMP-005) in `internal/platform/auth/`
as platform/cross-cutting code (NFR-007: no bounded-context imports). JWT is hand-rolled
on the standard library (`crypto/hmac`, `crypto/rsa`, `crypto/sha256`) — no new module
dependency, so `go test ./...` stays green without infra.

Packages / surface:
- `principal.go` — `Role` enum `{owner, member, viewer}` with hierarchy (ADR-0003);
  `Principal{UserID, ProjectID, OrganizationID, Role}` (org_id is a plain attribute,
  ADR-0002); context inject/extract (`NewContext`/`FromContext`); the FR-019 permission
  predicate `Authorize(principal, projectID, minRole)` + `CanAccessProject`, returning
  `ErrForbidden`.
- `claims.go` — application `Claims` <-> on-wire JWT claims (`sub`, `org_id`, `project_id`,
  `role`, `iss`, `iat`, `exp`); required-claim validation (`ErrInvalidClaims`).
- `token.go` — `Issuer`/`Verifier` for HS256 and RS256 (RS256 preferred per ADR-0012).
  Constant-time HMAC compare (`hmac.Equal`); algorithm pinned to the configured method to
  defend against `alg:none`/HS-RS confusion; expiry enforced with configurable clock-skew
  leeway. Sentinels: `ErrMalformedToken`, `ErrUnexpectedAlg`, `ErrInvalidSignature`,
  `ErrTokenExpired`, `ErrInvalidIssuer`.
- `middleware.go` — `Gateway(verifier, logger)` HTTP middleware: extracts the Bearer token,
  validates, injects the principal; **401** on missing/invalid token (AC-057), never logs
  the token (NFR-005). `RequireRole(min)` enforces role and returns **403** (AC-056).
- `httperror.go` — structured JSON error envelope `{"error":{"code","message"}}` with
  generic, non-leaking messages; `WriteUnauthorized`/`WriteForbidden` reusable by contexts.
- `keys.go` — PEM key parsing and `Verifier/IssuerFromConfig` + `Configured` bridge to
  `config.AuthConfig`.

Config: added `AuthConfig` (signing_method, secret, private/public key PEM, issuer,
token_ttl, clock_skew) to `internal/platform/config` with env wiring
(`CODEATLAS_AUTH_*`) and validation; defaults (HS256, 1h TTL, 60s skew, no secret) keep
existing config tests green and leave auth unconfigured unless a key is supplied.

Server wiring (`app/server/server.go`): health/readiness probes stay public; a protected
`/api/` subtree is mounted behind `auth.Gateway` only when a signing key is configured.
No protected feature endpoints exist yet (later cards add them OpenAPI-first), so the
gateway is a pure middleware and needs no OpenAPI spec/endpoint of its own. No token-issue
(login) endpoint was added — credential verification needs a User store/migration that does
not exist yet; `Issuer`/`IssuerFromConfig` are provided as the library that a later
auth-endpoint card will expose contract-first.

Tests: `go build ./...`, `go vet ./...`, `golangci-lint run` and `go test -race ./...` all
green. auth package coverage 87.3% (28 subtests): token issue/verify round-trip (HS256 &
RS256), expired, within-leeway, tampered, wrong-signature, wrong-issuer, malformed,
`alg:none` and HS/RS confusion, missing/invalid claims, config-error paths; the FR-019
`Authorize` predicate and role hierarchy; middleware 401 (no/invalid token) and 403
(insufficient role) paths and principal propagation; config bridge round-trips.

Scope note on ACs: AC-055/AC-056 (retrieval is filtered to the authorized project) and
AC-081 (no secrets in chunks/LLM payloads) are owned by the Retrieval and Ingestion
contexts, which are not yet implemented (only `doc.go` stubs). This card delivers the auth
foundation those ACs depend on and proves the underlying rules at the unit level: AC-057
(401 before any handler) is satisfied directly by `Gateway`; the AC-055/AC-056 project +
role denial logic is satisfied by `Authorize`/`RequireRole` and tested here. The named
`TestRetrieval_*` / `TestSecurity_*` tests belong to those downstream context cards and
will consume this package's `FromContext` + `Authorize`.

---

### Review cycle (kanban)

- **Build gate:** `go build ./...` + `go test -race ./...` PASSED.
- **Review cycle 1/3 — score 8.5** — crit 0, imp 0, minor 5. No correctness/security bugs; alg-pinning (rejects alg:none + HS/RS confusion), constant-time compare, verify-before-trust, fail-closed expiry, unspoofable context injection, NFR-007 clean.
- **Severity gate:** 8.5 ≥ 8, crit/imp = 0 → success (no fix cycle).
- **AC disposition (orchestrator):** CARD-002 delivers the FR-019 auth MECHANISM.
  - AC-057 (401 no token) — ✓ mechanism implemented + unit-tested (`Gateway`, middleware_test.go).
  - AC-056 (403 unauthorized project) — ✓ predicate implemented + unit-tested (`Authorize`/`RequireRole`); end-to-end "no retrieval executed against P3" wired by CARD-007.
  - AC-055 (chunk project-filtering) — deferred → CARD-006/007 (needs chunks/retrieval; `TestRetrieval_FiltersToAuthorizedProject` lands there).
  - AC-081 (no secrets in chunks/LLM) — deferred → CARD-004 (ingestion + secret scanner; `TestSecurity_NoSecretInChunksOrLLMPayloads` lands there).
- **Deferred minors (hardening follow-up):** future-iat/`nbf` validation; minimum HMAC secret length (≥32B); `aud` claim (needed only if ADR-0010 ever moves to service-per-context); RS256 key-size floor; unify 5xx error envelope when the API contract is formalized.
