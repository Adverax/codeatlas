package auth

import (
	"context"
	"errors"
	"testing"
)

func TestRole_AtLeast(t *testing.T) {
	tests := []struct {
		have Role
		min  Role
		want bool
	}{
		{RoleOwner, RoleViewer, true},
		{RoleOwner, RoleMember, true},
		{RoleOwner, RoleOwner, true},
		{RoleMember, RoleViewer, true},
		{RoleMember, RoleMember, true},
		{RoleMember, RoleOwner, false},
		{RoleViewer, RoleViewer, true},
		{RoleViewer, RoleMember, false},
		{Role("admin"), RoleViewer, false}, // unknown role grants nothing
	}
	for _, tt := range tests {
		if got := tt.have.AtLeast(tt.min); got != tt.want {
			t.Errorf("%s.AtLeast(%s) = %v, want %v", tt.have, tt.min, got, tt.want)
		}
	}
}

func TestRole_Valid(t *testing.T) {
	for _, r := range []Role{RoleOwner, RoleMember, RoleViewer} {
		if !r.Valid() {
			t.Errorf("%s should be valid", r)
		}
	}
	for _, r := range []Role{"", "admin", "Owner"} {
		if Role(r).Valid() {
			t.Errorf("%q should be invalid", r)
		}
	}
}

// TestAuthorize_PermissionPredicate exercises the FR-019 predicate that every
// context reuses (AC-055 authorized project access, AC-056 denial).
func TestAuthorize_PermissionPredicate(t *testing.T) {
	p := Principal{UserID: "u", ProjectID: "P1", OrganizationID: "org", Role: RoleMember}
	tests := []struct {
		name      string
		principal Principal
		project   string
		minRole   Role
		wantErr   bool
	}{
		{"member accesses own project as viewer-min", p, "P1", RoleViewer, false},
		{"member accesses own project as member-min", p, "P1", RoleMember, false},
		{"member denied owner-min on own project", p, "P1", RoleOwner, true}, // AC-056 (role)
		{"member denied other project P2", p, "P2", RoleViewer, true},        // AC-056 (project)
		{"member denied unscoped project P3", p, "P3", RoleViewer, true},     // AC-056
		{"empty target denied", p, "", RoleViewer, true},                     // never grant on empty
		{"unscoped principal denied", Principal{Role: RoleOwner}, "P1", RoleViewer, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Authorize(tt.principal, tt.project, tt.minRole)
			if tt.wantErr && !errors.Is(err, ErrForbidden) {
				t.Fatalf("Authorize: got %v, want ErrForbidden", err)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("Authorize: unexpected error %v", err)
			}
		})
	}
}

func TestCanAccessProject(t *testing.T) {
	p := Principal{ProjectID: "P1"}
	if !p.CanAccessProject("P1") {
		t.Error("should access own project")
	}
	if p.CanAccessProject("P2") {
		t.Error("should not access other project")
	}
	if p.CanAccessProject("") {
		t.Error("should not access empty project")
	}
	if (Principal{}).CanAccessProject("P1") {
		t.Error("unscoped principal should not access any project")
	}
}

func TestContext_RoundTrip(t *testing.T) {
	if _, ok := FromContext(context.Background()); ok {
		t.Fatal("empty context should carry no principal")
	}
	want := &Principal{UserID: "u", ProjectID: "P1", OrganizationID: "o", Role: RoleOwner}
	ctx := NewContext(context.Background(), want)
	got, ok := FromContext(ctx)
	if !ok {
		t.Fatal("principal not found in context")
	}
	if *got != *want {
		t.Fatalf("principal = %+v, want %+v", got, want)
	}
}
