package githost

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseGitHubURL(t *testing.T) {
	tests := []struct {
		url       string
		wantOwner string
		wantRepo  string
		wantErr   bool
	}{
		{"https://github.com/acme/repo", "acme", "repo", false},
		{"https://github.com/acme/repo.git", "acme", "repo", false},
		{"https://github.com/acme/repo/", "acme", "repo", false},
		{"not a url", "", "", true},
		{"https://github.com/acme", "", "", true},
		// host-pinning: non-github.com hosts must be rejected (SSRF prevention).
		{"https://internal.evil/acme/repo", "", "", true},
		{"http://github.com/acme/repo", "", "", true},
		{"ssh://github.com/acme/repo", "", "", true},
		// userinfo (credentials in URL) must be rejected to prevent leaking them
		// into the DB, event stream, or logs (NFR-005, SEC-001).
		{"https://user:pass@github.com/acme/repo", "", "", true},
		{"https://token@github.com/acme/repo", "", "", true},
	}
	for _, tt := range tests {
		owner, repo, err := parseGitHubURL(tt.url)
		if (err != nil) != tt.wantErr {
			t.Errorf("%q: err = %v, wantErr %v", tt.url, err, tt.wantErr)
			continue
		}
		if !tt.wantErr && (owner != tt.wantOwner || repo != tt.wantRepo) {
			t.Errorf("%q: got %s/%s want %s/%s", tt.url, owner, repo, tt.wantOwner, tt.wantRepo)
		}
	}
}

func TestGitHub_ValidateRepository_OK(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/repos/acme/repo" {
			http.Error(w, "bad path", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"default_branch":"develop","private":true,"language":"Go"}`))
	}))
	defer srv.Close()

	g := NewGitHub(WithBaseURL(srv.URL), WithMaxRetries(0))
	meta, err := g.ValidateRepository(context.Background(), "https://github.com/acme/repo", "ghp_secret")
	if err != nil {
		t.Fatalf("ValidateRepository: %v", err)
	}
	if meta.DefaultBranch != "develop" || !meta.Private || len(meta.Languages) != 1 || meta.Languages[0] != "Go" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	if gotAuth != "Bearer ghp_secret" {
		t.Fatalf("Authorization header = %q, want bearer token", gotAuth)
	}
}

// AC-002: a 404 from the host maps to ErrRepositoryNotFound.
func TestGitHub_ValidateRepository_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	g := NewGitHub(WithBaseURL(srv.URL), WithMaxRetries(2))
	_, err := g.ValidateRepository(context.Background(), "https://github.com/acme/missing", "ghp")
	if !errors.Is(err, ErrRepositoryNotFound) {
		t.Fatalf("err = %v, want ErrRepositoryNotFound", err)
	}
}

// AC-003: a host timeout maps to ErrGitHostUnavailable.
func TestGitHub_ValidateRepository_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	g := NewGitHub(
		WithBaseURL(srv.URL),
		WithHTTPClient(&http.Client{Timeout: 20 * time.Millisecond}),
		WithMaxRetries(1),
		WithBaseDelay(time.Millisecond),
	)
	_, err := g.ValidateRepository(context.Background(), "https://github.com/acme/repo", "ghp")
	if !errors.Is(err, ErrGitHostUnavailable) {
		t.Fatalf("err = %v, want ErrGitHostUnavailable", err)
	}
}

// ValidateRepository must return a CanonicalURL with no userinfo, no trailing
// slash, no query/fragment, regardless of the raw URL supplied by the caller.
func TestGitHub_ValidateRepository_ReturnsCanonicalURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/repo" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"default_branch":"main","private":false,"language":""}`))
	}))
	defer srv.Close()

	g := NewGitHub(WithBaseURL(srv.URL), WithMaxRetries(0))
	// Input has a trailing slash — the canonical URL must strip it.
	meta, err := g.ValidateRepository(context.Background(), "https://github.com/acme/repo/", "ghp")
	if err != nil {
		t.Fatalf("ValidateRepository: %v", err)
	}
	const want = "https://github.com/acme/repo"
	if meta.CanonicalURL != want {
		t.Fatalf("CanonicalURL = %q, want %q", meta.CanonicalURL, want)
	}
}

// 5xx is retried then surfaces as unavailable; a later success is returned.
func TestGitHub_ValidateRepository_RetriesThenSucceeds(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"default_branch":"main"}`))
	}))
	defer srv.Close()

	g := NewGitHub(WithBaseURL(srv.URL), WithMaxRetries(2), WithBaseDelay(time.Millisecond))
	meta, err := g.ValidateRepository(context.Background(), "https://github.com/acme/repo", "ghp")
	if err != nil {
		t.Fatalf("ValidateRepository: %v", err)
	}
	if meta.DefaultBranch != "main" {
		t.Fatalf("default branch = %q", meta.DefaultBranch)
	}
	if atomic.LoadInt32(&calls) < 2 {
		t.Fatalf("expected a retry, calls = %d", calls)
	}
}
