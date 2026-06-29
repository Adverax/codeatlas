package auth

import (
	"errors"
	"fmt"
	"time"
)

// ErrInvalidClaims indicates the token decoded successfully but is missing a
// required claim or carries an unknown role. It is mapped to 401 by the gateway
// (a token the system cannot trust is an authentication failure).
var ErrInvalidClaims = errors.New("auth: invalid or missing claims")

// Claims is the application-level view of a token's payload. It is the input to
// Issuer.Issue and the output of Verifier.Verify. Times are wall-clock UTC.
type Claims struct {
	// UserID maps to the registered "sub" claim.
	UserID string
	// ProjectID maps to the private "project_id" claim; optional.
	ProjectID string
	// OrganizationID maps to the private "org_id" claim (ADR-0002).
	OrganizationID string
	// Role maps to the private "role" claim (ADR-0003).
	Role Role
	// Issuer maps to "iss"; IssuedAt to "iat"; ExpiresAt to "exp". ExpiresAt and
	// IssuedAt are set by the Issuer when zero.
	Issuer    string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// Principal projects the verified claims into the request-context identity.
func (c Claims) Principal() *Principal {
	return &Principal{
		UserID:         c.UserID,
		ProjectID:      c.ProjectID,
		OrganizationID: c.OrganizationID,
		Role:           c.Role,
	}
}

// validate enforces the minimum claim set required to trust a principal:
// subject, organization, and a known role. project_id is optional.
func (c Claims) validate() error {
	if c.UserID == "" {
		return fmt.Errorf("%w: missing sub", ErrInvalidClaims)
	}
	if c.OrganizationID == "" {
		return fmt.Errorf("%w: missing org_id", ErrInvalidClaims)
	}
	if !c.Role.Valid() {
		return fmt.Errorf("%w: unknown role %q", ErrInvalidClaims, c.Role)
	}
	return nil
}

// wireClaims is the on-the-wire JSON shape using registered JWT claim names so
// the tokens interoperate with standard JWT tooling.
type wireClaims struct {
	Iss       string `json:"iss,omitempty"`
	Sub       string `json:"sub"`
	Iat       int64  `json:"iat,omitempty"`
	Exp       int64  `json:"exp"`
	ProjectID string `json:"project_id,omitempty"`
	OrgID     string `json:"org_id"`
	Role      string `json:"role"`
}

func (c Claims) toWire() wireClaims {
	w := wireClaims{
		Iss:       c.Issuer,
		Sub:       c.UserID,
		Exp:       c.ExpiresAt.Unix(),
		ProjectID: c.ProjectID,
		OrgID:     c.OrganizationID,
		Role:      string(c.Role),
	}
	if !c.IssuedAt.IsZero() {
		w.Iat = c.IssuedAt.Unix()
	}
	return w
}

func (w wireClaims) toClaims() Claims {
	c := Claims{
		Issuer:         w.Iss,
		UserID:         w.Sub,
		ProjectID:      w.ProjectID,
		OrganizationID: w.OrgID,
		Role:           Role(w.Role),
		ExpiresAt:      time.Unix(w.Exp, 0).UTC(),
	}
	if w.Iat != 0 {
		c.IssuedAt = time.Unix(w.Iat, 0).UTC()
	}
	return c
}
