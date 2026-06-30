package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/platform/auth"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
	pm "github.com/adverax/codeatlas/internal/projectmanagement"
	"github.com/adverax/codeatlas/internal/projectmanagement/config"
	pmevents "github.com/adverax/codeatlas/internal/projectmanagement/events"
	"github.com/adverax/codeatlas/internal/projectmanagement/githost"
	"github.com/adverax/codeatlas/internal/projectmanagement/project"
	"github.com/adverax/codeatlas/internal/projectmanagement/repository"
)

// --- in-memory fakes (no infra) ---

type fakeRepo struct {
	mu       sync.Mutex
	projects map[string]project.Project
	policies map[string]config.LLMDataPolicy
	events   []platformevents.Event
	rules    map[string]config.ExclusionRules
	conns    map[string]repository.Connection
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		projects: map[string]project.Project{},
		policies: map[string]config.LLMDataPolicy{},
		rules:    map[string]config.ExclusionRules{},
		conns:    map[string]repository.Connection{},
	}
}

func (f *fakeRepo) WithinTx(ctx context.Context, fn func(ctx context.Context, tx pm.Tx) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// snapshot to emulate rollback on error
	snapProjects := make(map[string]project.Project, len(f.projects))
	for k, v := range f.projects {
		snapProjects[k] = v
	}
	snapEvents := append([]platformevents.Event(nil), f.events...)
	snapPolicies := make(map[string]config.LLMDataPolicy, len(f.policies))
	for k, v := range f.policies {
		snapPolicies[k] = v
	}
	snapRules := make(map[string]config.ExclusionRules, len(f.rules))
	for k, v := range f.rules {
		snapRules[k] = v
	}
	snapConns := make(map[string]repository.Connection, len(f.conns))
	for k, v := range f.conns {
		snapConns[k] = v
	}
	tx := &fakeTx{r: f}
	if err := fn(ctx, tx); err != nil {
		f.projects = snapProjects
		f.events = snapEvents
		f.policies = snapPolicies
		f.rules = snapRules
		f.conns = snapConns
		return err
	}
	return nil
}

func (f *fakeRepo) GetProject(ctx context.Context, id string) (project.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.projects[id]
	if !ok {
		return project.Project{}, pm.ErrProjectNotFound
	}
	return p, nil
}

func (f *fakeRepo) GetLLMDataPolicy(ctx context.Context, projectID string) (config.LLMDataPolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.policies[projectID], nil
}

type fakeTx struct{ r *fakeRepo }

func (t *fakeTx) InsertProject(_ context.Context, p project.Project) error {
	t.r.projects[p.ID] = p
	return nil
}
func (t *fakeTx) GetProjectForUpdate(_ context.Context, id string) (project.Project, error) {
	p, ok := t.r.projects[id]
	if !ok {
		return project.Project{}, pm.ErrProjectNotFound
	}
	return p, nil
}
func (t *fakeTx) UpdateProject(_ context.Context, p project.Project) error {
	t.r.projects[p.ID] = p
	return nil
}
func (t *fakeTx) SaveConnection(_ context.Context, c repository.Connection) error {
	t.r.conns[c.ProjectID] = c
	return nil
}
func (t *fakeTx) SaveExclusionRules(_ context.Context, projectID string, r config.ExclusionRules) error {
	t.r.rules[projectID] = r
	return nil
}
func (t *fakeTx) SaveLLMDataPolicy(_ context.Context, projectID string, p config.LLMDataPolicy) error {
	t.r.policies[projectID] = p
	return nil
}
func (t *fakeTx) Publish(_ context.Context, e platformevents.Event) error {
	t.r.events = append(t.r.events, e)
	return nil
}

func (f *fakeRepo) eventTypes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.events))
	for _, e := range f.events {
		out = append(out, e.EventType)
	}
	return out
}

func (f *fakeRepo) hasEvent(t string) bool {
	for _, et := range f.eventTypes() {
		if et == t {
			return true
		}
	}
	return false
}

// fakeHost is a configurable Git host ACL.
type fakeHost struct {
	meta githost.RepoMetadata
	err  error
}

func (h fakeHost) ValidateRepository(context.Context, string, string) (githost.RepoMetadata, error) {
	return h.meta, h.err
}

// spyHost is a fakeHost that records whether ValidateRepository was called.
// Use it to assert that the probe runs before (or instead of) the external
// Git host call (e.g. the encryption_unavailable fail-closed path).
type spyHost struct {
	validateCalled bool
	meta           githost.RepoMetadata
	err            error
}

func (h *spyHost) ValidateRepository(_ context.Context, _, _ string) (githost.RepoMetadata, error) {
	h.validateCalled = true
	return h.meta, h.err
}

// --- test harness ---

func testCipher(t *testing.T) repository.Cipher {
	t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	c, err := repository.NewAESGCMCipher(key)
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	return c
}

func newServer(t *testing.T, repo pm.Repository, host githost.Provider) http.Handler {
	t.Helper()
	svc := pm.NewService(repo, host, testCipher(t), nil)
	mux := http.NewServeMux()
	Mount(mux, svc)
	return mux
}

// newServerWithCipher is like newServer but allows injecting a specific Cipher.
// Use it to test cipher-related paths such as encryption_unavailable (503).
func newServerWithCipher(t *testing.T, repo pm.Repository, host githost.Provider, cipher repository.Cipher) http.Handler {
	t.Helper()
	svc := pm.NewService(repo, host, cipher, nil)
	mux := http.NewServeMux()
	Mount(mux, svc)
	return mux
}

func do(t *testing.T, h http.Handler, method, path string, p *auth.Principal, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if p != nil {
		req = req.WithContext(auth.NewContext(req.Context(), p))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeErr(t *testing.T, rec *httptest.ResponseRecorder) errorResponse {
	t.Helper()
	var e errorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, rec.Body.String())
	}
	return e
}

func owner(projectID string) *auth.Principal {
	return &auth.Principal{UserID: "u-owner", ProjectID: projectID, OrganizationID: "org-1", Role: auth.RoleOwner}
}
func member(projectID string) *auth.Principal {
	return &auth.Principal{UserID: "u-mem", ProjectID: projectID, OrganizationID: "org-1", Role: auth.RoleMember}
}
func viewer(projectID string) *auth.Principal {
	return &auth.Principal{UserID: "u-view", ProjectID: projectID, OrganizationID: "org-1", Role: auth.RoleViewer}
}

// --- AC-001: create project, connect repo, ingestion auto-starts (POL-001) ---

func TestCreateProject_ConnectsRepoAndStartsIngestion(t *testing.T) {
	repo := newFakeRepo()
	host := fakeHost{meta: githost.RepoMetadata{DefaultBranch: "main", CanonicalURL: "https://github.com/acme/repo"}}
	h := newServer(t, repo, host)

	// Create project (201).
	rec := do(t, h, http.MethodPost, "/api/projects", member(""), createProjectRequest{Name: "Atlas"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	var created createProjectResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if !repo.hasEvent("project.project_created") {
		t.Fatalf("ProjectCreated not emitted; events=%v", repo.eventTypes())
	}

	// Connect repository (202; ingestion starts off the event).
	rec = do(t, h, http.MethodPost, "/api/projects/"+created.ProjectID+"/repository",
		member(created.ProjectID), connectRepositoryRequest{RepositoryURL: "https://github.com/acme/repo", Token: "ghp_x"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("connect: status = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}
	if !repo.hasEvent("project.repository_connected") {
		t.Fatalf("RepositoryConnected not emitted; events=%v", repo.eventTypes())
	}
	// PAT stored encrypted, never plaintext.
	conn := repo.conns[created.ProjectID]
	if bytes.Contains(conn.EncryptedToken, []byte("ghp_x")) {
		t.Fatalf("PAT stored in plaintext")
	}
}

// --- AC-002: 404 from host -> 422 repository_not_found, no event ---

func TestConnectRepository_RejectsInvalidURL(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	host := fakeHost{err: githost.ErrRepositoryNotFound}
	h := newServer(t, repo, host)

	rec := do(t, h, http.MethodPost, "/api/projects/p-1/repository", member("p-1"),
		connectRepositoryRequest{RepositoryURL: "https://github.com/acme/missing", Token: "ghp"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErr(t, rec).Code; got != "repository_not_found" {
		t.Fatalf("code = %q, want repository_not_found", got)
	}
	if repo.hasEvent("project.repository_connected") {
		t.Fatalf("RepositoryConnected must not be emitted")
	}
}

// --- AC-003: host timeout -> 503 git_host_unavailable, no event ---

func TestConnectRepository_HandlesGitHostTimeout(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	host := fakeHost{err: githost.ErrGitHostUnavailable}
	h := newServer(t, repo, host)

	rec := do(t, h, http.MethodPost, "/api/projects/p-1/repository", member("p-1"),
		connectRepositoryRequest{RepositoryURL: "https://github.com/acme/repo", Token: "ghp"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErr(t, rec).Code; got != "git_host_unavailable" {
		t.Fatalf("code = %q, want git_host_unavailable", got)
	}
	if repo.hasEvent("project.repository_connected") {
		t.Fatalf("RepositoryConnected must not be emitted")
	}
}

// --- AC-004: viewer cannot create a project -> 403, nothing persisted ---

func TestCreateProject_DeniesUnauthorizedUser(t *testing.T) {
	repo := newFakeRepo()
	h := newServer(t, repo, fakeHost{})

	rec := do(t, h, http.MethodPost, "/api/projects", viewer(""), createProjectRequest{Name: "Atlas"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	if len(repo.projects) != 0 {
		t.Fatalf("no project should be persisted, got %d", len(repo.projects))
	}
	if len(repo.events) != 0 {
		t.Fatalf("no event should be emitted")
	}
}

// --- AC-006: invalid exclusion pattern -> 422, no event ---

func TestConfigureExclusionRules_RejectsInvalidPattern(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	h := newServer(t, repo, fakeHost{})

	rec := do(t, h, http.MethodPost, "/api/projects/p-1/exclusions", member("p-1"),
		configureExclusionsRequest{Patterns: []string{"src/[a-z"}})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErr(t, rec).Code; got != "invalid_exclusion_pattern" {
		t.Fatalf("code = %q, want invalid_exclusion_pattern", got)
	}
	if repo.hasEvent("project.exclusion_rules_configured") {
		t.Fatalf("ExclusionRulesConfigured must not be emitted")
	}
}

func TestConfigureExclusionRules_Valid(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	h := newServer(t, repo, fakeHost{})

	rec := do(t, h, http.MethodPost, "/api/projects/p-1/exclusions", member("p-1"),
		configureExclusionsRequest{Patterns: config.DefaultExclusionRules().Patterns})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if !repo.hasEvent("project.exclusion_rules_configured") {
		t.Fatalf("ExclusionRulesConfigured not emitted")
	}
}

// --- AC-059: invalid policy value -> 422 invalid_policy_value ---

func TestLLMDataPolicy_RejectsInvalidPolicyValue(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	h := newServer(t, repo, fakeHost{})

	rec := do(t, h, http.MethodPut, "/api/projects/p-1/llm-policy", owner("p-1"),
		configureLLMPolicyRequest{PolicyValue: "invalid_option"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErr(t, rec).Code; got != "invalid_policy_value" {
		t.Fatalf("code = %q, want invalid_policy_value", got)
	}
	if repo.hasEvent("project.llm_data_policy_configured") {
		t.Fatalf("LLMDataPolicyConfigured must not be emitted")
	}
}

// --- AC-060: non-admin (member) cannot change LLM policy -> 403, no event ---

func TestLLMDataPolicy_DeniesNonAdminUser(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	h := newServer(t, repo, fakeHost{})

	rec := do(t, h, http.MethodPut, "/api/projects/p-1/llm-policy", member("p-1"),
		configureLLMPolicyRequest{PolicyValue: "deny_external_llm"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	if repo.hasEvent("project.llm_data_policy_configured") {
		t.Fatalf("LLMDataPolicyConfigured must not be emitted")
	}
}

func TestLLMDataPolicy_OwnerCanConfigure(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	h := newServer(t, repo, fakeHost{})

	rec := do(t, h, http.MethodPut, "/api/projects/p-1/llm-policy", owner("p-1"),
		configureLLMPolicyRequest{PolicyValue: "deny_external_llm"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if repo.policies["p-1"] != config.PolicyDenyExternalLLM {
		t.Fatalf("policy not stored: %q", repo.policies["p-1"])
	}
}

// Cross-project access is denied (FR-019): a token scoped to another project.
func TestConnectRepository_DeniesCrossProject(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	h := newServer(t, repo, fakeHost{meta: githost.RepoMetadata{DefaultBranch: "main"}})

	rec := do(t, h, http.MethodPost, "/api/projects/p-1/repository", member("p-OTHER"),
		connectRepositoryRequest{RepositoryURL: "https://github.com/acme/repo", Token: "ghp"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
}

// Unauthenticated request (no principal in context) must return 401 unauthorized.
func TestConnectRepository_UnauthenticatedReturns401(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	h := newServer(t, repo, fakeHost{meta: githost.RepoMetadata{DefaultBranch: "main"}})

	// p == nil: no auth.Principal placed in context.
	rec := do(t, h, http.MethodPost, "/api/projects/p-1/repository", nil,
		connectRepositoryRequest{RepositoryURL: "https://github.com/acme/repo", Token: "ghp"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErr(t, rec).Code; got != "unauthorized" {
		t.Fatalf("code = %q, want unauthorized", got)
	}
	if repo.hasEvent("project.repository_connected") {
		t.Fatalf("RepositoryConnected must not be emitted for unauthenticated request")
	}
}

func seedProject(t *testing.T, repo *fakeRepo, id string) {
	t.Helper()
	p := project.Rehydrate(id, "Atlas", "org-1", "u-owner", "", project.StatusPending, nil, time.Time{}, time.Time{})
	repo.projects[id] = p
}

// TestReindex_RejectsNonExistentProject covers AC-042 (FR-014): TriggerReindex for
// a project_id that does not exist returns 404 with error code "project_not_found".
func TestReindex_RejectsNonExistentProject(t *testing.T) {
	repo := newFakeRepo() // no projects seeded
	host := fakeHost{meta: githost.RepoMetadata{DefaultBranch: "main"}}
	h := newServer(t, repo, host)

	rec := do(t, h, http.MethodPost, "/api/projects/missing/reindex", member("missing"),
		map[string]string{})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	if e := decodeErr(t, rec); e.Code != "project_not_found" {
		t.Fatalf("error code = %q, want project_not_found", e.Code)
	}
}

// TestConnectRepository_StoresCanonicalURL verifies that the service persists and
// emits the canonical URL returned by the Git host adapter, NOT the raw input
// supplied by the caller (NFR-005, SEC-001). A trailing slash in the caller
// input must be absent from the stored connection, the project aggregate, and
// the RepositoryConnected event payload.
func TestConnectRepository_StoresCanonicalURL(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")
	// fakeHost returns the canonical form regardless of the raw URL it receives.
	host := fakeHost{meta: githost.RepoMetadata{
		DefaultBranch: "main",
		CanonicalURL:  "https://github.com/acme/repo",
	}}
	h := newServer(t, repo, host)

	// Send input URL with a trailing slash — caller-supplied raw value.
	rec := do(t, h, http.MethodPost, "/api/projects/p-1/repository", member("p-1"),
		connectRepositoryRequest{RepositoryURL: "https://github.com/acme/repo/", Token: "ghp"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}

	const canonical = "https://github.com/acme/repo"

	// Assert stored connection URL is canonical (no trailing slash, no credentials).
	conn := repo.conns["p-1"]
	if conn.RepositoryURL != canonical {
		t.Fatalf("stored connection RepositoryURL = %q, want canonical %q", conn.RepositoryURL, canonical)
	}

	// Assert project aggregate URL is canonical.
	p := repo.projects["p-1"]
	if p.RepositoryURL != canonical {
		t.Fatalf("project RepositoryURL = %q, want canonical %q", p.RepositoryURL, canonical)
	}

	// Assert the RepositoryConnected event payload URL is canonical.
	for _, e := range repo.events {
		if e.EventType != pmevents.TypeRepositoryConnected {
			continue
		}
		var payload pmevents.RepositoryConnectedPayload
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("decode RepositoryConnected payload: %v", err)
		}
		if payload.RepositoryURL != canonical {
			t.Fatalf("event payload RepositoryURL = %q, want canonical %q", payload.RepositoryURL, canonical)
		}
		return
	}
	t.Fatal("RepositoryConnected event not found in outbox")
}

// TestConnectRepository_EncryptionUnavailable_503_BeforeGitHostCall verifies the
// fail-closed behaviour: when the PAT cipher is unavailable, ConnectRepository
// must return 503 encryption_unavailable immediately, and must NOT call the
// external Git host (so the PAT is never transmitted before we can encrypt it).
func TestConnectRepository_EncryptionUnavailable_503_BeforeGitHostCall(t *testing.T) {
	repo := newFakeRepo()
	seedProject(t, repo, "p-1")

	// spyHost whose ValidateRepository must NOT be called; the cipher probe must
	// short-circuit the flow before any outbound network request.
	spy := &spyHost{}
	h := newServerWithCipher(t, repo, spy, repository.UnavailableCipher{})

	rec := do(t, h, http.MethodPost, "/api/projects/p-1/repository", member("p-1"),
		connectRepositoryRequest{RepositoryURL: "https://github.com/acme/repo", Token: "ghp"})

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErr(t, rec).Code; got != "encryption_unavailable" {
		t.Fatalf("error code = %q, want encryption_unavailable", got)
	}
	if spy.validateCalled {
		t.Fatal("ValidateRepository must NOT be called when the PAT cipher is unavailable")
	}
	if repo.hasEvent("project.repository_connected") {
		t.Fatal("RepositoryConnected must not be emitted when encryption is unavailable")
	}
}
