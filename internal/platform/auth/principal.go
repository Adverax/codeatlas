// Package auth is the security perimeter for codeatlas (COMP-005, ADR-0012).
//
// It issues and validates stateless JWT bearer tokens and exposes an HTTP
// gateway middleware that every inbound request passes through before reaching
// a context handler. The middleware validates the token signature, enforces
// expiry/clock-skew, and injects a verified, typed Principal into the request
// context so downstream handlers never parse raw headers. Each bounded context
// then applies the FR-019 permission filter (user_id, project_id,
// organization_id, role) on its own queries using the injected principal.
//
// Data-model alignment:
//   - organization_id is a plain attribute claim, not an entity (ADR-0002).
//   - role is the fixed enum {owner, member, viewer} carried on the user-project
//     membership and projected into the token (ADR-0003).
//
// This package is platform/cross-cutting: it must not import any bounded
// context (NFR-007). It depends only on the standard library and
// internal/platform/config.
package auth

import (
	"context"
	"errors"
)

// Role is the fixed membership role enum (ADR-0003). The three values are
// stable for MVP; adding a value is a deliberate code change, not configuration.
type Role string

const (
	// RoleOwner created the project; has full control. Implicitly satisfies the
	// permissions of member and viewer (see AtLeast).
	RoleOwner Role = "owner"
	// RoleMember has write-equivalent collaboration access.
	RoleMember Role = "member"
	// RoleViewer has read-only access.
	RoleViewer Role = "viewer"
)

// rank orders the roles for hierarchy checks. A higher rank implicitly grants
// every permission of a lower rank (ADR-0003 notes the hierarchy is not
// model-enforced and must be implemented explicitly — this is that place).
func (r Role) rank() int {
	switch r {
	case RoleOwner:
		return 3
	case RoleMember:
		return 2
	case RoleViewer:
		return 1
	default:
		return 0
	}
}

// Valid reports whether r is one of the three known roles.
func (r Role) Valid() bool { return r.rank() > 0 }

// AtLeast reports whether r grants at least the permissions of min, using the
// owner > member > viewer hierarchy.
func (r Role) AtLeast(min Role) bool { return r.rank() >= min.rank() && r.Valid() }

// Principal is the verified identity injected into the request context by the
// gateway middleware. Downstream handlers read it via FromContext and never
// re-validate the token (ADR-0012).
type Principal struct {
	// UserID is the authenticated subject (JWT "sub").
	UserID string
	// ProjectID is the project the token is scoped to, if any. An empty value
	// means the token is not project-scoped; project-scoped operations must then
	// be denied by the FR-019 filter.
	ProjectID string
	// OrganizationID is a plain grouping attribute (ADR-0002), never an entity.
	OrganizationID string
	// Role is the membership role for ProjectID (ADR-0003).
	Role Role
}

// ErrForbidden is returned by the authorization predicates when a verified
// principal lacks the permission required for an operation. The gateway maps it
// to HTTP 403 (ADR-0012, AC-056).
var ErrForbidden = errors.New("auth: insufficient permission")

// CanAccessProject reports whether the principal is authorized to act on
// projectID. A project-scoped token may only access its own project (FR-019,
// AC-055/AC-056); a request with no token never reaches this check.
func (p Principal) CanAccessProject(projectID string) bool {
	if projectID == "" || p.ProjectID == "" {
		return false
	}
	return p.ProjectID == projectID
}

// Authorize applies the FR-019 permission predicate: the principal must be
// scoped to projectID and hold at least minRole. It returns nil when access is
// granted, or ErrForbidden otherwise. This is the single predicate every
// context reuses so the role/membership rule is defined once (ADR-0012).
func Authorize(p Principal, projectID string, minRole Role) error {
	if !p.CanAccessProject(projectID) {
		return ErrForbidden
	}
	if !p.Role.AtLeast(minRole) {
		return ErrForbidden
	}
	return nil
}

// ctxKey is an unexported context key type so principals cannot collide with or
// be overwritten by other packages.
type ctxKey struct{}

// NewContext returns a copy of ctx carrying the verified principal.
func NewContext(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// FromContext extracts the principal injected by the gateway middleware. The
// boolean is false when the request did not pass through authentication.
func FromContext(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(*Principal)
	return p, ok && p != nil
}
