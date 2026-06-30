package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/adverax/codeatlas/internal/platform/auth"
	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/embed"
	"github.com/adverax/codeatlas/internal/retrieval/query"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// stubRetriever returns a fixed hit list (and optional error) for any request.
type stubRetriever struct {
	hits []search.ChunkHit
	err  error
}

func (s stubRetriever) Retrieve(_ context.Context, _ search.Request) ([]search.ChunkHit, error) {
	return s.hits, s.err
}

func newHandler(t *testing.T) http.Handler {
	t.Helper()
	return newHandlerWith(t, stubRetriever{hits: []search.ChunkHit{{
		ChunkID: "c1", FilePath: "internal/auth/auth.go", StartLine: 1, EndLine: 20,
		SymbolName: "Authenticate", SnapshotID: "snap-1", CommitHash: "deadbeef",
		Content: "package auth", Score: 0.91,
	}}})
}

func newHandlerWith(t *testing.T, ret query.Retriever) http.Handler {
	t.Helper()
	svc, err := query.NewService(
		query.NewMemoryStore(10),
		ret,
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

// TestRetrieval_RejectsUnauthenticatedRequest covers FR-019: a request with NO
// principal in context (no JWT / no auth) is rejected with 401 before any
// retrieval or generation is performed.
func TestRetrieval_RejectsUnauthenticatedRequest(t *testing.T) {
	h := newHandler(t)
	rec := do(t, h, nil, "proj-1", map[string]string{"question": "q"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401", rec.Code)
	}
}

// TestRetrieval_DeniesAccessToUnauthorizedProject covers FR-019: a principal
// scoped to a different project than the path project_id is rejected with 403
// before any retrieval or generation is performed.
func TestRetrieval_DeniesAccessToUnauthorizedProject(t *testing.T) {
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

// TestSubmitQuestion_WhitespaceQuestion covers a whitespace-only question: it must
// be a 400 invalid_request, not surface as a 500 from the service layer.
func TestSubmitQuestion_WhitespaceQuestion(t *testing.T) {
	h := newHandler(t)
	rec := do(t, h, viewer("proj-1"), "proj-1", map[string]string{"question": "   \t\n  "})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400; body=%s", rec.Code, rec.Body.String())
	}
	var resp errorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Code != "invalid_request" {
		t.Errorf("code=%q want invalid_request", resp.Code)
	}
}

// TestSubmitQuestion_Timeout covers the NFR-003 timeout mapping: a retrieval that
// fails with context.DeadlineExceeded must surface as 503 retrieval_timeout, not 500.
func TestSubmitQuestion_Timeout(t *testing.T) {
	h := newHandlerWith(t, stubRetriever{err: context.DeadlineExceeded})
	rec := do(t, h, viewer("proj-1"), "proj-1", map[string]string{"question": "explain auth"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", rec.Code, rec.Body.String())
	}
	var resp errorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Code != "retrieval_timeout" {
		t.Errorf("code=%q want retrieval_timeout", resp.Code)
	}
}

// TestSubmitQuestion_EmbedUnavailable covers EXT-003: a transient 5xx from the
// embedding provider must surface as 503 upstream_unavailable, not 500
// retrieval_failed, so callers can distinguish a retryable upstream outage from
// a server programming error.
func TestSubmitQuestion_EmbedUnavailable(t *testing.T) {
	// Simulate the error as it arrives at the retriever boundary: the embed
	// UnavailableError wrapped in a retrieval context (matching the real Engine path).
	transientErr := fmt.Errorf("search: embed query: %w", &embed.UnavailableError{Status: 503, Body: "service unavailable"})
	h := newHandlerWith(t, stubRetriever{err: transientErr})
	rec := do(t, h, viewer("proj-1"), "proj-1", map[string]string{"question": "explain auth"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%s", rec.Code, rec.Body.String())
	}
	var resp errorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Code != "upstream_unavailable" {
		t.Errorf("code=%q want upstream_unavailable", resp.Code)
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
