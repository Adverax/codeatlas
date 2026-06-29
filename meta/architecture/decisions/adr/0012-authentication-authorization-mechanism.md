# ADR-0012: Authentication & Authorization Mechanism

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

FR-019 and its acceptance criteria require that the system authenticate every API caller
(AC-057: missing or invalid token → 401 Unauthorized) and authorize access to project
and organizational resources (AC-004: unauthorized project creation → 403; AC-019 and
AC-056: unauthorized cross-project retrieval → 403). No authentication mechanism has been
selected; DEC-002 and DEC-003 define only the data model (`organization_id` as an
attribute, `role` as an enum on the membership record) and do not specify how these values
reach the authorization check at runtime.

The system must support at least two deployment topologies (ADR-0010: modular monolith vs
service-per-context), which means the chosen mechanism should work without process-boundary
assumptions. NFR-005 requires that no sensitive data (credentials, tokens) leak through
the system; the chosen mechanism must not persist credentials beyond what is necessary for
token validation.

The Git-host integration (DEC-001, EXT-001) uses personal access tokens for repository
access; there is an option to reuse the OAuth flow from that host for user authentication,
but this creates a hard external dependency on the Git host's identity provider for every
API call.

## Decision

We will adopt stateless JWT bearer tokens as the authentication mechanism. A lightweight
auth/identity module issues signed JWTs containing `user_id`, `organization_id`, and
`role` claims upon successful credential verification. An API gateway middleware (or an
equivalent in-process HTTP middleware in the monolith topology) validates the JWT
signature on every request and injects the verified principal into the request context.
Each bounded context then applies the FR-019 permission filter (`user_id`, `project_id`,
`organization_id`, `role`) on its own queries, using the injected principal rather than
re-validating the token. This satisfies AC-057 (401 on missing/invalid token) at the
gateway layer and AC-004/AC-019/AC-056 (403 on authorization failure) at the context
layer. The approach is stateless on the hot path, works under both deploy topologies from
ADR-0010, and requires no session store for token validation.

## Alternatives considered

### OIDC delegated to external provider

Delegate authentication to an external OIDC provider or the Git host's OAuth flow
(reusing the EXT-001 relationship from DEC-001). The system would map the external
identity to a local User and derive role from the membership record. Rejected for MVP
because it introduces a hard runtime dependency on an external identity provider for
every API call, increases integration scope beyond what MVP requires, and the OAuth/OIDC
redirect flow adds complexity not present in any current user story. The option remains
available post-MVP and may be revisited if DEC-001 chooses `github_specific` and Git-host
OAuth becomes a natural fit.

## Consequences

### Positive

- Stateless token validation on the hot path — no session store lookup per request,
  which supports horizontal scaling and is consistent with NFR-005 (no credential
  persistence beyond the token lifetime).
- A single validation point (the gateway middleware) means all contexts receive a
  trusted, pre-verified principal; contexts do not import authentication logic.
- Compatible with both modular-monolith and service-per-context topologies (ADR-0010):
  in the monolith the middleware is an HTTP handler chain; in the service topology it is
  a gateway or sidecar.
- AC-057 (401) is enforced at the perimeter; AC-004/AC-019/AC-056 (403) are enforced
  at the context layer using the role and organization\_id values from ADR-0002/ADR-0003.

### Negative

- Token revocation requires either short TTLs (increasing re-authentication frequency)
  or a denylist (re-introducing a shared store on the validation path), negating some
  stateless benefits.
- Authorization logic (the FR-019 filter) must be applied consistently in every context
  that handles protected queries; there is no single enforcement point for authorization
  beyond the gateway's authentication check.

### Neutral

- The auth/identity module must be operational at startup; it is a dependency of the
  gateway middleware and must be included in the Docker Compose stack (CON-004).
- JWT claims (`user_id`, `organization_id`, `role`) must match the data model defined
  in ADR-0002 (organization\_id as plain string) and ADR-0003 (role as fixed enum);
  claim format changes require a coordinated token/model update.
- Token signing keys and rotation policy are an operational concern not resolved by
  this ADR; they must be addressed in deployment runbooks.

## References

- DEC-012 (resolved by this ADR)
- FR-019 (authentication and authorization filtering requirements)
- AC-057 (401 on missing/invalid token), AC-004, AC-019, AC-056 (403 on authorization failure)
- NFR-005 (zero sensitive-data leakage — constrains credential handling)
- CON-004 (Docker Compose deployment topology — auth module must fit within it)
- ADR-0001 (Git-host integration — potential OAuth reuse if github\_specific is chosen)
- ADR-0002 (organization\_id tenancy model — provides the org claim value)
- ADR-0003 (role model — provides the role claim value and enum definition)
- ADR-0010 (deployment topology — both options must be compatible with this mechanism)

## History

- 2026-06-29: Created — adopted `jwt_gateway_enforced` mechanism: stateless JWT bearer
  tokens validated at the API gateway, with FR-019 permission filters applied per-context
  using injected principal claims, satisfying AC-057/AC-004/AC-019/AC-056.
