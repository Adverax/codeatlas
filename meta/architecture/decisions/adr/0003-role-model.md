# ADR-0003: Role Model

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

`role` appears as a retrieval-filter dimension in the permission model (FR-019, TERM-024)
and as a gate on LLM data-policy decisions, but the current requirements provide no
definition of what roles exist, how they are assigned, whether role is an attribute of
the user–project relationship or a first-class entity, or whether roles have a hierarchy.

The system must satisfy FR-019 (filter retrieval by role), support an onboarding flow
(inviting members to projects), and apply role-based permission checks in authorization
middleware. CON-006 excludes multi-tenant enterprise RBAC from MVP scope, which rules out
custom roles, fine-grained ACL, and organization-level role management.

The three observable role distinctions in the user stories are: the user who creates a
project (owner), users who collaborate on it with write-equivalent access (member), and
users with read-only access (viewer). No story requires role hierarchy enforcement by the
model, role delegation, or per-organization custom roles.

## Decision

We will model `role` as a fixed enum `{owner, member, viewer}` stored as a column on the
user–project membership record. Role assignment is performed via an `InviteProjectMember`
command. Permission checks in all contexts hard-code the three role values; no Role entity
exists. This satisfies FR-019 (role as a filter dimension) and covers the onboarding and
LLM policy-gate requirements with the smallest possible model surface, consistent with
CON-006 (enterprise RBAC out of scope).

## Alternatives considered

### Role entity with configurable permissions

A Role entity with configurable fine-grained permissions, supporting custom roles per
organization and flexible ACL assignment. Rejected because it significantly exceeds MVP
scope, directly contradicts CON-006, and introduces an additional aggregate not referenced
in any current user story. The complexity it adds — custom role creation, permission
assignment, role hierarchy — is not justified by any identified requirement.

## Consequences

### Positive

- Simplest model that covers all MVP role-based requirements: onboarding, retrieval
  filtering (FR-019), and the LLM-policy gate.
- No additional Role aggregate; the permission model is fully captured by three enum
  values that are stable for MVP, reducing implementation and testing surface.
- Role assignment via `InviteProjectMember` is straightforward and auditable via a
  MemberInvited domain event.

### Negative

- Adding a new role value post-MVP requires a code change to the enum definition and
  all permission-check sites; it cannot be done by configuration alone.
- No model-enforced role hierarchy (e.g., owner implicitly inheriting member permissions)
  — this must be implemented explicitly in each permission-check function or middleware.

### Neutral

- The three role values and their semantics must be documented as constants shared
  across contexts that apply permission filters; changes require coordinated updates.
- The authorization mechanism (ADR-0012) injects role from the validated JWT into each
  context's query filter; the membership record is the authoritative source.
- `organization_id` tenancy (ADR-0002) and the role model are independent; organization
  filtering and role filtering compose as separate predicates in FR-019 queries.

## References

- DEC-003 (resolved by this ADR)
- TERM-024 (role glossary definition)
- FR-019 (retrieval filtering: user\_id, project\_id, organization\_id, role)
- CON-006 (multi-tenant enterprise RBAC out of scope for MVP)
- ADR-0002 (organization\_id tenancy model that composes with role filtering)
- ADR-0012 (authentication and authorization mechanism that enforces role-based access)

## History

- 2026-06-29: Created — adopted `fixed_enum_on_membership` role model with values
  `{owner, member, viewer}` on the user–project membership record, satisfying FR-019
  and the LLM-policy gate without introducing a Role entity, per CON-006 constraints.
