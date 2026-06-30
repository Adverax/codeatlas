package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/adverax/codeatlas/internal/platform/auth"
	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/query"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// stubRetriever returns a fixed hit list for any request.
type stubRetriever struct{ hits []search.ChunkHit }

func (s stubRetriever) Retrieve(_ context.Context, _ search.Request) ([]search.ChunkHit, error) {
	return s.hits, nil
}

func newHandler(t *testing.T) http.Handler {
	t.Helper()
	svc, err := query.NewService(
		query.NewMemoryStore(10),
		stubRetriever{hits: []search.ChunkHit{{
			ChunkID: "c1", FilePath: "internal/auth/auth.go", StartLine: 1, EndLine: 20,
			SymbolName: "Authenticate", SnapshotID: "snap-1", CommitHash: "deadbeef",
			Content: "package auth", Score: 0.91,
		}}},
		assembly.New(assembly.Options{MaxTokens: 4000, MaxChunks: 50}),
		nil, nil, query.Options{TopK: 10},
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	mux := http.NewServeMux()
	Mount(mux, svc)
	return mux
}

func do(t *testing.T, h http.Handler, p *auth.Principal, projectID string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/questions", &buf)
	if p != nil {
		req = req.WithContext(auth.NewContext(req.Context(), p))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func viewer(projectID string) *auth.Principal {
	return &auth.Principal{UserID: "u", ProjectID: projectID, OrganizationID: "o", Role: auth.RoleViewer}
}

// TestSubmitQuestion_OK verifies the happy path returns the assembled context with
// citation metadata.
func TestSubmitQuestion_OK(t *testing.T) {
	h := newHandler(t)
	rec := do(t, h, viewer("proj-1"), "proj-1", map[string]string{"question": "explain auth"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp submitQuestionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Context) != 1 {
		t.Fatalf("expected 1 context chunk, got %d", len(resp.Context))
	}
	c := resp.Context[0]
	if c.FilePath == "" || c.SymbolName == "" || c.SnapshotID == "" || c.EndLine == 0 {
		t.Errorf("citation metadata incomplete: %+v", c)
	}
	if resp.QuestionID == "" || resp.SessionID == "" {
		t.Error("expected question_id and session_id in response")
	}
}

// TestSubmitQuestion_Unauthorized covers the 401 path: no principal in context.
func TestSubmitQuestion_Unauthorized(t *testing.T) {
	h := newHandler(t)
	rec := do(t, h, nil, "proj-1", map[string]string{"question": "q"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401", rec.Code)
	}
}

// TestSubmitQuestion_Forbidden covers the 403 path: principal scoped to a
// different project (FR-019).
func TestSubmitQuestion_Forbidden(t *testing.T) {
	h := newHandler(t)
	rec := do(t, h, viewer("other-proj"), "proj-1", map[string]string{"question": "q"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d want 403", rec.Code)
	}
}

// TestSubmitQuestion_BadRequest covers a missing question.
func TestSubmitQuestion_BadRequest(t *testing.T) {
	h := newHandler(t)
	rec := do(t, h, viewer("proj-1"), "proj-1", map[string]string{"session_id": "s"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400", rec.Code)
	}
}

// TestSubmitQuestion_MalformedBody covers an unparseable body.
func TestSubmitQuestion_MalformedBody(t *testing.T) {
	h := newHandler(t)
	req := httptest.NewRequest(http.MethodPost, "/api/projects/proj-1/questions", bytes.NewBufferString("{not json"))
	req = req.WithContext(auth.NewContext(req.Context(), viewer("proj-1")))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400", rec.Code)
	}
}
