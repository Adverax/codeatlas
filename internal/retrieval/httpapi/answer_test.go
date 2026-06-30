package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/generation"
	"github.com/adverax/codeatlas/internal/retrieval/query"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// capturingRetriever records the most recent search.Request it received, allowing
// tests to assert that the service forwards the correct project scope.
type capturingRetriever struct {
	lastReq search.Request
	hits    []search.ChunkHit
}

func (c *capturingRetriever) Retrieve(_ context.Context, req search.Request) ([]search.ChunkHit, error) {
	c.lastReq = req
	return c.hits, nil
}

// fakeGenerator is a scriptable query.Generator for contract tests.
type fakeGenerator struct {
	answer query.Answer
	err    error
}

func (f fakeGenerator) Generate(_ context.Context, in query.GenerateInput) (query.Answer, error) {
	if f.err != nil {
		return query.Answer{}, f.err
	}
	// Echo the read-path insufficiency so the contract reflects it.
	a := f.answer
	if in.InsufficientEvidence {
		a.InsufficientEvidence = true
	}
	return a, nil
}

func newAnswerHandler(t *testing.T, ret query.Retriever, gen query.Generator) http.Handler {
	t.Helper()
	svc, err := query.NewService(
		query.NewMemoryStore(10),
		ret,
		assembly.New(assembly.Options{MaxTokens: 4000, MaxChunks: 50}),
		nil, gen, query.Options{TopK: 10},
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	mux := http.NewServeMux()
	Mount(mux, svc)
	return mux
}

func decodeAnswer(t *testing.T, body []byte) submitQuestionResponse {
	t.Helper()
	var r submitQuestionResponse
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return r
}

// TestSubmitQuestion_ReturnsAnswerWithCitations covers AC-016: the answer carries
// >=1 citation with file_path, line range and commit_hash.
func TestSubmitQuestion_ReturnsAnswerWithCitations(t *testing.T) {
	ret := stubRetriever{hits: []search.ChunkHit{{
		ChunkID: "c1", FilePath: "internal/auth/jwt.go", StartLine: 10, EndLine: 40,
		SymbolName: "ValidateToken", SnapshotID: "snap-1", CommitHash: "deadbeef",
		Content: "func ValidateToken()", Score: 0.95,
	}}}
	gen := fakeGenerator{answer: query.Answer{
		Text:      "Facts:\n- JWT validation is in ValidateToken [1]\n",
		Facts:     []query.Fact{{Statement: "JWT validation is in ValidateToken", Citations: []query.Citation{{ChunkID: "c1", FilePath: "internal/auth/jwt.go", StartLine: 10, EndLine: 40, CommitHash: "deadbeef"}}}},
		Citations: []query.Citation{{ChunkID: "c1", FilePath: "internal/auth/jwt.go", StartLine: 10, EndLine: 40, CommitHash: "deadbeef"}},
		Model:     "fake-model",
	}}
	h := newAnswerHandler(t, ret, gen)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{Question: "Where is JWT validation implemented?"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	r := decodeAnswer(t, rec.Body.Bytes())
	if r.Answer == nil {
		t.Fatalf("response has no answer")
	}
	if len(r.Answer.Citations) < 1 {
		t.Fatalf("answer must carry >=1 citation (INV-009)")
	}
	c := r.Answer.Citations[0]
	if c.FilePath == "" || c.StartLine == 0 || c.EndLine == 0 || c.CommitHash == "" {
		t.Fatalf("citation missing required fields: %+v", c)
	}
}

// TestSubmitQuestion_InsufficientEvidenceResponse covers AC-017/AC-023: the answer
// flags insufficient evidence with an explicit statement.
func TestSubmitQuestion_InsufficientEvidenceResponse(t *testing.T) {
	// No hits -> read path flags insufficient evidence.
	ret := stubRetriever{hits: nil}
	gen := fakeGenerator{answer: query.Answer{
		Text:                 "I cannot confirm an answer ... the retrieved evidence is insufficient.",
		InsufficientEvidence: true,
	}}
	h := newAnswerHandler(t, ret, gen)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{Question: "How does JWT validation work?"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	r := decodeAnswer(t, rec.Body.Bytes())
	if !r.InsufficientEvidence {
		t.Fatalf("read-path insufficient_evidence flag not set")
	}
	if r.Answer == nil || !r.Answer.InsufficientEvidence {
		t.Fatalf("answer should flag insufficient evidence")
	}
	low := strings.ToLower(r.Answer.Text)
	if !strings.Contains(low, "cannot confirm") && !strings.Contains(low, "insufficient") {
		t.Fatalf("missing explicit insufficiency statement: %s", r.Answer.Text)
	}
}

// TestSubmitQuestion_HandlesLLMProviderUnavailable covers AC-018: a provider 503
// maps to 503 llm_unavailable.
func TestSubmitQuestion_HandlesLLMProviderUnavailable(t *testing.T) {
	ret := stubRetriever{hits: []search.ChunkHit{{ChunkID: "c1", Content: "x", Score: 0.9}}}
	gen := fakeGenerator{err: &generation.UnavailableError{Status: 503, Body: "down"}}
	h := newAnswerHandler(t, ret, gen)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{Question: "q"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	var e errorResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if e.Code != "llm_unavailable" {
		t.Fatalf("code = %q, want llm_unavailable", e.Code)
	}
}

// TestSubmitQuestion_PolicyDenied covers ADR-0017/AC-058 at the boundary: a denied
// policy maps to 503 llm_policy_denied.
func TestSubmitQuestion_PolicyDenied(t *testing.T) {
	ret := stubRetriever{hits: []search.ChunkHit{{ChunkID: "c1", Content: "x", Score: 0.9}}}
	gen := fakeGenerator{err: &generation.PolicyDeniedError{ProjectID: "p1"}}
	h := newAnswerHandler(t, ret, gen)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{Question: "q"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	var e errorResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if e.Code != "llm_policy_denied" {
		t.Fatalf("code = %q, want llm_policy_denied", e.Code)
	}
}

// TestRetrieval_FiltersToAuthorizedProject covers FR-019: a request authorized for
// project P retrieves only P's chunks — the service forwards the path project_id as
// the search scope. We use a capturingRetriever seeded with chunks for project P and
// assert both that the retriever was called with ProjectID "p1" and that the
// returned citations carry chunks from that project (SnapshotID "snap-p1").
func TestRetrieval_FiltersToAuthorizedProject(t *testing.T) {
	cap := &capturingRetriever{hits: []search.ChunkHit{{
		ChunkID: "c1", FilePath: "internal/auth/jwt.go", StartLine: 1, EndLine: 10,
		SnapshotID: "snap-p1", CommitHash: "abc",
		Content: "func ValidateToken()", Score: 0.95,
	}}}
	gen := fakeGenerator{answer: query.Answer{
		Text:      "Facts:\n- Found in JWT [1]\n",
		Citations: []query.Citation{{ChunkID: "c1", FilePath: "internal/auth/jwt.go", SnapshotID: "snap-p1", CommitHash: "abc"}},
	}}
	h := newAnswerHandler(t, cap, gen)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{Question: "Where is JWT validation?"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	// Assert the retriever was called with the path project_id as the search scope.
	if cap.lastReq.ProjectID != "p1" {
		t.Fatalf("retriever called with ProjectID=%q, want %q", cap.lastReq.ProjectID, "p1")
	}
	// Assert returned context chunks carry the expected project's snapshot.
	r := decodeAnswer(t, rec.Body.Bytes())
	for _, chunk := range r.Context {
		if chunk.SnapshotID != "snap-p1" {
			t.Fatalf("context chunk has SnapshotID=%q, want snap-p1 (cross-project leak)", chunk.SnapshotID)
		}
	}
}

// TestSubmitQuestion_DeniesAccessToUnauthorizedProject is the answer-handler-level
// analog of TestRetrieval_DeniesAccessToUnauthorizedProject: a principal scoped to a
// different project than the path project_id (cross-project request) must be rejected
// with 403, and no retrieval or generation is performed.
func TestSubmitQuestion_DeniesAccessToUnauthorizedProject(t *testing.T) {
	gen := fakeGenerator{answer: query.Answer{Text: "should never be reached"}}
	h := newAnswerHandler(t, stubRetriever{hits: []search.ChunkHit{{ChunkID: "c1", Content: "x", Score: 0.9}}}, gen)
	// Principal is scoped to "other-project" but the path says "p1".
	rec := do(t, h, viewer("other-project"), "p1", submitQuestionRequest{Question: "Who has access?"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (cross-project principal must be denied)", rec.Code)
	}
}

// TestSubmitQuestion_InsufficientEvidenceWhenNoJWT verifies FR-019: a request with
// no/invalid auth (no principal in context) must NOT leak an answer. The handler
// returns 401 (unauthenticated) before any retrieval or generation occurs.
//
// Note: the AC name references "insufficient evidence" as the outcome of leaking no
// answer. The correct HTTP status for unauthenticated access is 401, not an
// insufficient-evidence body — the test asserts 401 to reflect the real production
// path: the FR-019 auth gate fires before the retrieval pipeline runs.
func TestSubmitQuestion_InsufficientEvidenceWhenNoJWT(t *testing.T) {
	gen := fakeGenerator{answer: query.Answer{Text: "should never be reached"}}
	h := newAnswerHandler(t, stubRetriever{hits: []search.ChunkHit{{ChunkID: "c1", Content: "x", Score: 0.9}}}, gen)
	// No principal injected (nil) — simulates a request with no JWT.
	rec := do(t, h, nil, "p1", submitQuestionRequest{Question: "What is the auth flow?"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (unauthenticated request must not produce an answer)", rec.Code)
	}
	// Confirm no answer body was generated.
	var resp submitQuestionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err == nil && resp.Answer != nil {
		t.Fatalf("unauthenticated request leaked a generated answer: %+v", resp.Answer)
	}
}
