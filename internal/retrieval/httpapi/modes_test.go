package httpapi

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/generation"
	"github.com/adverax/codeatlas/internal/retrieval/query"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// scriptedProvider is a fake generation.Provider that returns a completion chosen by
// the SYSTEM prompt it receives. This lets a CARD-013 test verify two things at once:
// that the mode-specific prompt actually drove generation (risk vs onboarding vs
// standard), and that the real generation pipeline (citation enforcement, INV-009)
// produced a confident answer from the scripted JSON.
type scriptedProvider struct {
	risk     string
	onboard  string
	standard string
}

func (p scriptedProvider) Complete(_ context.Context, req generation.CompletionRequest) (generation.CompletionResponse, error) {
	var sys string
	for _, m := range req.Messages {
		if m.Role == generation.RoleSystem {
			sys = m.Content
		}
	}
	content := p.standard
	switch {
	case strings.Contains(sys, "risk analyst"):
		content = p.risk
	case strings.Contains(sys, "onboarding guide"):
		content = p.onboard
	}
	return generation.CompletionResponse{Content: content, Model: "fake-model", PromptTokens: 10, CompletionTokens: 5}, nil
}

// flagRetriever records whether Retrieve was ever called, so a test can assert the
// auth gate short-circuits the pipeline before retrieval (AC-027).
type flagRetriever struct {
	mu     sync.Mutex
	called bool
	hits   []search.ChunkHit
}

func (f *flagRetriever) Retrieve(_ context.Context, _ search.Request) ([]search.ChunkHit, error) {
	f.mu.Lock()
	f.called = true
	f.mu.Unlock()
	return f.hits, nil
}

// newModeHandler wires the REAL query service and REAL answer generator (over a
// scripted provider) so the mode tests exercise the whole retrieve->generate->shape
// pipeline end to end, just as production does.
func newModeHandler(t *testing.T, ret query.Retriever, prov generation.Provider) http.Handler {
	t.Helper()
	gen, err := generation.New(prov, nil, nil, nil, generation.Options{Model: "fake-model"})
	if err != nil {
		t.Fatalf("generation.New: %v", err)
	}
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

// paymentsChunksNoTests are payments-module chunks with NO test file and NO ADR — the
// AC-025/AC-026 fixture.
func paymentsChunksNoTests() []search.ChunkHit {
	return []search.ChunkHit{
		{ChunkID: "c1", FilePath: "internal/payments/service.go", StartLine: 1, EndLine: 40,
			SymbolName: "Reconcile", SnapshotID: "snap-1", CommitHash: "abc123",
			Content: "func Reconcile() error { return nil }", Score: 0.94},
		{ChunkID: "c2", FilePath: "internal/payments/handler.go", StartLine: 1, EndLine: 30,
			SymbolName: "Handle", SnapshotID: "snap-1", CommitHash: "abc123",
			Content: "func Handle() {}", Score: 0.88},
	}
}

// TestRiskAnalysis_IdentifiesMissingTestsAndADR covers AC-025: a Tech Lead asks for
// the architectural risks in the payments module (no tests, no ADR). The answer must
// list >=2 risks, each citing a file path inside the payments module.
func TestRiskAnalysis_IdentifiesMissingTestsAndADR(t *testing.T) {
	prov := scriptedProvider{
		// The model surfaces one ADR-absence risk; the "missing tests" risk is
		// guaranteed deterministically by the risk flow (AC-026), giving >=2 total.
		risk: `{"facts":[{"statement":"No ADR records the payments reconciliation design, so the rationale is undocumented","citations":[1]}],"reasoning":["undocumented design is hard to evolve safely"],"assumptions":[]}`,
	}
	h := newModeHandler(t, stubRetriever{hits: paymentsChunksNoTests()}, prov)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{
		Question: "What are the architectural risks in the payments module?",
		Mode:     "risk",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	r := decodeAnswer(t, rec.Body.Bytes())
	if r.Mode != "risk" {
		t.Fatalf("mode=%q, want risk", r.Mode)
	}
	if r.Answer == nil || r.Answer.InsufficientEvidence {
		t.Fatalf("expected a confident answer, got %+v", r.Answer)
	}
	if len(r.Answer.Facts) < 2 {
		t.Fatalf("expected >=2 risks, got %d: %+v", len(r.Answer.Facts), r.Answer.Facts)
	}
	for i, f := range r.Answer.Facts {
		if len(f.Citations) == 0 {
			t.Fatalf("risk %d has no citation: %q", i, f.Statement)
		}
		if !strings.HasPrefix(f.Citations[0].FilePath, "internal/payments") {
			t.Fatalf("risk %d cites %q, want a path inside the payments module", i, f.Citations[0].FilePath)
		}
	}
}

// TestRiskAnalysis_FlagsMissingTestsAsRisk covers AC-026: a module with no test files
// must yield an explicit "missing tests" risk citing the module DIRECTORY. The
// injected statement is evidence-scoped (retrieval absence), not an absolute claim.
func TestRiskAnalysis_FlagsMissingTestsAsRisk(t *testing.T) {
	prov := scriptedProvider{
		risk: `{"facts":[{"statement":"Reconcile swallows errors by returning nil","citations":[1]}],"reasoning":[],"assumptions":[]}`,
	}
	h := newModeHandler(t, stubRetriever{hits: paymentsChunksNoTests()}, prov)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{
		Question: "Risks in the payments module?",
		Mode:     "risk",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	r := decodeAnswer(t, rec.Body.Bytes())
	// Look for the injected test-absence risk using evidence-scoped wording
	// ("indexed sources" / "test coverage could not be confirmed") rather than the
	// old absolute claim ("missing tests / behavior is unverified").
	var missing *fact
	for i := range r.Answer.Facts {
		low := strings.ToLower(r.Answer.Facts[i].Statement)
		if strings.Contains(low, "indexed sources") || strings.Contains(low, "test coverage could not be confirmed") {
			missing = &r.Answer.Facts[i]
			break
		}
	}
	if missing == nil {
		t.Fatalf("no test-absence risk present (expected evidence-scoped wording): %+v", r.Answer.Facts)
	}
	if len(missing.Citations) == 0 {
		t.Fatalf("missing-tests risk has no citation")
	}
	if got := missing.Citations[0].FilePath; got != "internal/payments" {
		t.Fatalf("missing-tests risk cites %q, want the module directory %q", got, "internal/payments")
	}
}

// TestOnboarding_GeneratesPlanWithSteps covers AC-028: with README/docker-compose/
// Makefile indexed, the onboarding plan has >=4 steps and each step cites >=1 source.
func TestOnboarding_GeneratesPlanWithSteps(t *testing.T) {
	hits := []search.ChunkHit{
		{ChunkID: "r1", FilePath: "README.md", StartLine: 1, EndLine: 20, ChunkType: "markdown_section",
			SnapshotID: "snap-1", CommitHash: "abc", Content: "# Acme\nRun make up to start.", Score: 0.95},
		{ChunkID: "d1", FilePath: "docker-compose.yml", StartLine: 1, EndLine: 30,
			SnapshotID: "snap-1", CommitHash: "abc", Content: "services:\n  api:\n    build: .", Score: 0.9},
		{ChunkID: "m1", FilePath: "Makefile", StartLine: 1, EndLine: 15,
			SnapshotID: "snap-1", CommitHash: "abc", Content: "up:\n\tdocker compose up", Score: 0.88},
		{ChunkID: "s1", FilePath: "internal/app/server.go", StartLine: 1, EndLine: 40,
			SnapshotID: "snap-1", CommitHash: "abc", Content: "func main() {}", Score: 0.8},
	}
	prov := scriptedProvider{
		onboard: `{"facts":[` +
			`{"statement":"Run the project with make up, which starts docker compose","citations":[3,2]},` +
			`{"statement":"Read the README for an overview","citations":[1]},` +
			`{"statement":"Study internal/app where the server entry point lives","citations":[4]},` +
			`{"statement":"Ask the team which business processes the api service owns","citations":[4]}` +
			`],"reasoning":["ordered from running to understanding"],"assumptions":[]}`,
	}
	h := newModeHandler(t, stubRetriever{hits: hits}, prov)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{
		Question: "Generate an onboarding plan for a new developer",
		Mode:     "onboarding",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	r := decodeAnswer(t, rec.Body.Bytes())
	if r.Mode != "onboarding" {
		t.Fatalf("mode=%q, want onboarding", r.Mode)
	}
	if r.Answer == nil || r.Answer.InsufficientEvidence {
		t.Fatalf("expected a confident plan, got %+v", r.Answer)
	}
	if len(r.Answer.Facts) < 4 {
		t.Fatalf("expected >=4 steps, got %d", len(r.Answer.Facts))
	}
	for i, f := range r.Answer.Facts {
		if len(f.Citations) == 0 {
			t.Fatalf("step %d has no citation: %q", i, f.Statement)
		}
	}
}

// TestOnboarding_HandlesNoReadmeGracefully covers AC-029: with no README/setup docs
// indexed, the plan must explicitly note the absence and point to the team, without
// fabricating setup steps.
func TestOnboarding_HandlesNoReadmeGracefully(t *testing.T) {
	// Only code chunks are indexed — no README/docker-compose/Makefile/docs.
	hits := []search.ChunkHit{
		{ChunkID: "s1", FilePath: "internal/app/server.go", StartLine: 1, EndLine: 40,
			SnapshotID: "snap-1", CommitHash: "abc", Content: "func main() {}", Score: 0.9},
		{ChunkID: "s2", FilePath: "internal/app/router.go", StartLine: 1, EndLine: 30,
			SnapshotID: "snap-1", CommitHash: "abc", Content: "func routes() {}", Score: 0.85},
	}
	prov := scriptedProvider{
		// The model only studies code (no setup steps fabricated); the no-setup-docs
		// note is guaranteed by the onboarding flow.
		onboard: `{"facts":[{"statement":"Study internal/app to learn the server entry point","citations":[1]}],"reasoning":[],"assumptions":[]}`,
	}
	h := newModeHandler(t, stubRetriever{hits: hits}, prov)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{
		Question: "Generate an onboarding plan for a new developer",
		Mode:     "onboarding",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	r := decodeAnswer(t, rec.Body.Bytes())
	if r.Answer == nil || r.Answer.InsufficientEvidence {
		t.Fatalf("expected an emitted plan, got %+v", r.Answer)
	}
	low := strings.ToLower(answerText(r.Answer))
	if !strings.Contains(low, "no readme") && !strings.Contains(low, "setup documentation") {
		t.Fatalf("plan does not note the absence of setup docs: %s", answerText(r.Answer))
	}
	if !strings.Contains(low, "ask the team") {
		t.Fatalf("plan does not direct the reader to ask the team: %s", answerText(r.Answer))
	}
}

// TestRiskAnalysis_DeniesUnauthorizedProject covers AC-027: a user without access to
// project P asking a risk question targeting P gets 403 and NO retrieval runs.
func TestRiskAnalysis_DeniesUnauthorizedProject(t *testing.T) {
	ret := &flagRetriever{hits: paymentsChunksNoTests()}
	h := newModeHandler(t, ret, scriptedProvider{risk: `{"facts":[],"reasoning":[],"assumptions":[]}`})
	// Principal scoped to "other"; the request targets "p1".
	rec := do(t, h, viewer("other"), "p1", submitQuestionRequest{
		Question: "What are the risks in this project?",
		Mode:     "risk",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d, want 403", rec.Code)
	}
	ret.mu.Lock()
	called := ret.called
	ret.mu.Unlock()
	if called {
		t.Fatalf("retrieval ran for an unauthorized project (AC-027 violated)")
	}
}

// TestModeClassification_InfersRiskWithoutExplicitMode verifies the heuristic seam:
// a risk-shaped question with no explicit mode still routes to risk mode.
func TestModeClassification_InfersRiskWithoutExplicitMode(t *testing.T) {
	prov := scriptedProvider{
		risk:     `{"facts":[{"statement":"Reconcile swallows errors","citations":[1]}],"reasoning":[],"assumptions":[]}`,
		standard: `{"facts":[{"statement":"standard path should not run","citations":[1]}],"reasoning":[],"assumptions":[]}`,
	}
	h := newModeHandler(t, stubRetriever{hits: paymentsChunksNoTests()}, prov)
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{
		Question: "What are the risks in the payments module?", // no Mode set
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	r := decodeAnswer(t, rec.Body.Bytes())
	if r.Mode != "risk" {
		t.Fatalf("classified mode=%q, want risk", r.Mode)
	}
}

// TestMode_RejectsUnknownValue verifies the contract guard: an unrecognized mode is a
// 400, not a silent downgrade.
func TestMode_RejectsUnknownValue(t *testing.T) {
	h := newModeHandler(t, stubRetriever{hits: paymentsChunksNoTests()}, scriptedProvider{})
	rec := do(t, h, viewer("p1"), "p1", submitQuestionRequest{Question: "x", Mode: "bogus"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400", rec.Code)
	}
}

// answerText returns the rendered answer text for assertions.
func answerText(a *answerBody) string {
	if a == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(a.Text)
	for _, f := range a.Facts {
		b.WriteString("\n")
		b.WriteString(f.Statement)
	}
	return b.String()
}
