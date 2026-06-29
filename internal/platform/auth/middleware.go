package auth

import (
	"log/slog"
	"net/http"
	"strings"
)

// Gateway is the authentication perimeter middleware (ADR-0012). It extracts the
// Bearer token, validates it with the Verifier, and injects the resulting
// Principal into the request context. It returns 401 (structured JSON) for a
// missing or invalid token and otherwise delegates to next with the principal
// available via FromContext.
//
// The middleware authenticates only; per-resource authorization (the FR-019
// role/project filter, 403) is enforced downstream via RequireRole or directly
// with Authorize, because the target project is known only at the handler/route
// layer.
func Gateway(v *Verifier, logger *slog.Logger) func(http.Handler) http.Handler {
	if v == nil {
		panic("auth: Gateway requires a non-nil Verifier")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := bearerToken(r)
			if !ok {
				// AC-057: missing token -> 401 before any handler runs.
				WriteUnauthorized(w)
				return
			}
			claims, err := v.Verify(token)
			if err != nil {
				// Log at debug only, with the error kind but never the token, so
				// the security audit trail carries no secret material (NFR-005).
				logger.Debug("auth: token rejected",
					slog.String("path", r.URL.Path),
					slog.String("reason", err.Error()))
				WriteUnauthorized(w)
				return
			}
			ctx := NewContext(r.Context(), claims.Principal())
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RequireRole returns middleware that admits a request only when an
// authenticated principal holds at least min (owner > member > viewer). It must
// be chained after Gateway. A request without a principal yields 401; a
// principal with an insufficient role yields 403 (AC-056). Project-scoped
// authorization that depends on the target project id should call Authorize in
// the handler instead.
func RequireRole(min Role) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := FromContext(r.Context())
			if !ok {
				WriteUnauthorized(w)
				return
			}
			if !p.Role.AtLeast(min) {
				WriteForbidden(w)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// bearerToken extracts the token from an "Authorization: Bearer <token>" header.
// The scheme match is case-insensitive per RFC 7235; an empty or malformed
// header yields ok=false.
func bearerToken(r *http.Request) (string, bool) {
	const prefix = "bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(h[len(prefix):])
	if token == "" {
		return "", false
	}
	return token, true
}
