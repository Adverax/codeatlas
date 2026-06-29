# ADR-0002: organization_id Tenancy Model

**Status:** Accepted  
**Date:** 2026-06-29  
**Deciders:** @roman.miakotin  
**Revised:** —

## Context

The requirements surface `organization_id` as a retrieval-filter dimension (FR-019) and
glossary term (TERM-023): every project belongs to an organization, and retrieval results
must be scoped by organization. However, the current domain model contains no Organization
aggregate, no user stories about creating or managing organizations, and no
organization-level commands or events. CON-006 explicitly excludes multi-tenant enterprise
RBAC from MVP scope.

The tension is between two design forces: (1) using `organization_id` only as a plain
attribute is sufficient for all current filtering requirements and incurs zero additional
aggregate surface; (2) deferring the introduction of an Organization entity risks a costly
schema migration and backfill if org-level features are added post-MVP.

The project operates under a constraint (CON-006) that enterprise tenancy management is
out of scope. `project_id` is the primary access-control and retrieval boundary; FR-019
only requires `organization_id` as a secondary grouping label for multi-project views.

## Decision

We will model `organization_id` as a non-null string column on the `Project` and `User`
tables, with no Organization entity, no organization-management commands, and no
organization-domain events. This satisfies FR-019 (retrieval filtering by organization)
because the filter can be applied as a SQL predicate on the column without requiring a
separate aggregate, and it is consistent with CON-006 (enterprise RBAC out of scope).
`project_id` remains the primary retrieval and authorization boundary;
`organization_id` is a secondary grouping label only.

## Alternatives considered

### Lightweight organization entity

Introduce a minimal Organization entity (id, name, owner\_user\_id) with Project carrying a
non-null FK, plus `CreateOrganization` and `AddProjectToOrganization` commands. This would
give a clean referential constraint and a natural extension point for post-MVP RBAC.
Rejected because it adds at least two new aggregates and approximately four user stories not
in the current scope, directly contradicts CON-006 (enterprise RBAC out of scope), and
risks over-engineering for an MVP where multi-organization management is not a user need.

## Consequences

### Positive

- Zero additional aggregate surface; the domain model stays lean and consistent with the
  MVP scope defined by CON-006.
- Sufficient to satisfy FR-019 retrieval filtering (by organization\_id) with a simple SQL
  `WHERE` predicate; no join to an Organization table required.
- Avoids any organizational-management command/event complexity in the event model for MVP.

### Negative

- Adding an Organization entity post-MVP will require a schema migration to convert the
  plain string column to a proper FK reference, plus a data backfill of existing rows.
- No org-level invariants (e.g., maximum projects per organization) can be enforced by the
  domain model without an entity; any such constraints must be applied at the application
  layer.

### Neutral

- The value of `organization_id` on `User` and `Project` must be populated by callers at
  creation time; no Organization aggregate validates or normalizes it.
- The role model (ADR-0003) and the authorization mechanism (ADR-0012) apply filters using
  `organization_id` as a plain attribute; this is consistent with `attribute_only`.
- A future Organization entity, if introduced, will follow the same bounded-context
  ownership as Project Management (CTX-001).

## References

- DEC-002 (resolved by this ADR)
- TERM-023 (organization\_id glossary definition)
- FR-019 (retrieval filtering: user\_id, project\_id, organization\_id, role)
- CON-006 (multi-tenant enterprise RBAC out of scope for MVP)
- ADR-0003 (role model that references organization\_id for permission filtering)
- ADR-0012 (authentication and authorization mechanism that enforces FR-019 filters)

## History

- 2026-06-29: Created — adopted `attribute_only` model for `organization_id` to satisfy
  FR-019 retrieval filtering without introducing an Organization aggregate, consistent
  with the CON-006 constraint that enterprise RBAC is out of MVP scope.
