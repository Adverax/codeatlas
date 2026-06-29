package auth

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testGateway(t *testing.T) (*Issuer, func(http.Handler) http.Handler) {
	t.Helper()
	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	iss, ver := newHSPair(t, now)
	return iss, Gateway(ver, nil)
}

// capturePrincipal is a terminal handler that records the injected principal and
// returns 200, so tests can assert the gateway propagated it.
func capturePrincipal(seen **Principal) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := FromContext(r.Context())
		*seen = p
		w.WriteHeader(http.StatusOK)
	})
}

func decodeError(t *testing.T, body io.Reader) errorEnvelope {
	t.Helper()
	var env errorEnvelope
	if err := json.NewDecoder(body).Decode(&env); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	return env
}

func TestGateway_NoToken_401(t *testing.T) {
	_, gw := testGateway(t)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)

	gw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("handler must not run without a token") // AC-057
	})).ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
	if env := decodeError(t, rr.Body); env.Error.Code != codeUnauthorized {
		t.Fatalf("error code = %q, want %q", env.Error.Code, codeUnauthorized)
	}
	if rr.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("missing WWW-Authenticate: Bearer header")
	}
}

func TestGateway_InvalidToken_401(t *testing.T) {
	_, gw := testGateway(t)
	for _, h := range []string{"Bearer garbage.token.here", "Bearer ", "Basic abc", "Bearer"} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
		req.Header.Set("Authorization", h)
		gw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatalf("handler must not run for header %q", h)
		})).ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("header %q: status = %d, want 401", h, rr.Code)
		}
	}
}

func TestGateway_ValidToken_InjectsPrincipal(t *testing.T) {
	iss, gw := testGateway(t)
	token, err := iss.Issue(Claims{UserID: "u", ProjectID: "P1", OrganizationID: "org", Role: RoleMember})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	var seen *Principal
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)

	gw(capturePrincipal(&seen)).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if seen == nil {
		t.Fatal("principal not injected into context")
	}
	if seen.UserID != "u" || seen.ProjectID != "P1" || seen.OrganizationID != "org" || seen.Role != RoleMember {
		t.Fatalf("principal = %+v", seen)
	}
}

// case-insensitive scheme per RFC 7235.
func TestGateway_LowercaseBearerScheme(t *testing.T) {
	iss, gw := testGateway(t)
	token, _ := iss.Issue(Claims{UserID: "u", OrganizationID: "org", Role: RoleViewer})
	var seen *Principal
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	req.Header.Set("Authorization", "bearer "+token)
	gw(capturePrincipal(&seen)).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || seen == nil {
		t.Fatalf("lowercase bearer: status=%d principal=%v", rr.Code, seen)
	}
}

func TestRequireRole(t *testing.T) {
	iss, gw := testGateway(t)
	tests := []struct {
		name     string
		role     Role
		min      Role
		wantCode int
	}{
		{"owner meets owner-min", RoleOwner, RoleOwner, http.StatusOK},
		{"member meets viewer-min", RoleMember, RoleViewer, http.StatusOK},
		{"viewer fails member-min", RoleViewer, RoleMember, http.StatusForbidden}, // AC-056
		{"member fails owner-min", RoleMember, RoleOwner, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token, _ := iss.Issue(Claims{UserID: "u", ProjectID: "P1", OrganizationID: "org", Role: tt.role})
			handler := gw(RequireRole(tt.min)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})))
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			handler.ServeHTTP(rr, req)
			if rr.Code != tt.wantCode {
				t.Fatalf("status = %d, want %d", rr.Code, tt.wantCode)
			}
			if tt.wantCode == http.StatusForbidden {
				if env := decodeError(t, rr.Body); env.Error.Code != codeForbidden {
					t.Errorf("error code = %q, want %q", env.Error.Code, codeForbidden)
				}
			}
		})
	}
}

func TestRequireRole_NoPrincipal_401(t *testing.T) {
	// RequireRole used without a preceding Gateway (no principal in context).
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	RequireRole(RoleViewer)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("handler must not run without a principal")
	})).ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
}
