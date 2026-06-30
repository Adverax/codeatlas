package generation

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/query"
)

// fakeProvider is a recording, scriptable Provider for unit tests.
type fakeProvider struct {
	calls   int32
	lastReq CompletionRequest
	content string
	resp    CompletionResponse
	err     error
}

func (f *fakeProvider) Complete(_ context.Context, req CompletionRequest) (CompletionResponse, error) {
	atomic.AddInt32(&f.calls, 1)
	f.lastReq = req
	if f.err != nil {
		return CompletionResponse{}, f.err
	}
	r := f.resp
	if r.Content == "" {
		r.Content = f.content
	}
	if r.Model == "" {
		r.Model = "fake-model"
	}
	return r, nil
}

func (f *fakeProvider) callCount() int { return int(atomic.LoadInt32(&f.calls)) }

func chunk(id, path, content string, start, end int, sym string) assembly.ContextChunk {
	return assembly.ContextChunk{
		ChunkID: id, FilePath: path, StartLine: start, EndLine: end,
		SymbolName: sym, SnapshotID: "snap-1", CommitHash: "abc123", Content: content,
	}
}

func inputWith(chunks ...assembly.ContextChunk) query.GenerateInput {
	return query.GenerateInput{
		ProjectID:  "p1",
		QuestionID: "q1",
		Question:   "Where is JWT validation implemented?",
		Context:    assembly.AssembledContext{Chunks: chunks},
	}
}

func newGen(t *testing.T, p Provider, policy PolicyProvider) *Generator {
	t.Helper()
	g, err := New(p, policy, nil, nil, Options{Model: "fake-model", PromptCostPer1K: 0.01, CompletionCostPer1K: 0.03})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return g
}

// TestAnswer_SeparatesFactsReasoningAssumptions covers AC-020: the answer text has
// distinct Facts / Reasoning / Assumptions sections and each fact is cited.
func TestAnswer_SeparatesFactsReasoningAssumptions(t *testing.T) {
	p := &fakeProvider{content: `{
		"facts": [
			{"statement": "JWT validation lives in auth.ValidateToken", "citations": [1]},
			{"statement": "It checks the signature with the configured key", "citations": [2]}
		],
		"reasoning": ["The middleware likely calls ValidateToken on each request"],
		"assumptions": ["Token rotation is handled elsewhere"]
	}`}
	g := newGen(t, p, nil)
	ans, err := g.Generate(context.Background(),
		inputWith(
			chunk("c1", "internal/auth/token.go", "func ValidateToken()", 10, 30, "ValidateToken"),
			chunk("c2", "internal/auth/key.go", "func verify()", 5, 15, "verify"),
		))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(ans.Facts) != 2 {
		t.Fatalf("want 2 facts, got %d", len(ans.Facts))
	}
	for _, f := range ans.Facts {
		if len(f.Citations) == 0 {
			t.Fatalf("fact %q has no citation (INV-009/INV-010)", f.Statement)
		}
	}
	for _, section := range []string{"Facts:", "Reasoning:", "Assumptions:"} {
		if !strings.Contains(ans.Text, section) {
			t.Fatalf("answer text missing %q section:\n%s", section, ans.Text)
		}
	}
	if ans.InsufficientEvidence {
		t.Fatalf("confident answer should not flag insufficient evidence")
	}
	if len(ans.Citations) != 2 {
		t.Fatalf("want 2 de-duplicated citations, got %d", len(ans.Citations))
	}
}

// TestAnswer_NoUnsourcedClaimsInFactsSection covers AC-021: a fact the model
// emits with no (or an out-of-range) citation is dropped from the Facts section.
func TestAnswer_NoUnsourcedClaimsInFactsSection(t *testing.T) {
	p := &fakeProvider{content: `{
		"facts": [
			{"statement": "Grounded claim", "citations": [1]},
			{"statement": "Unsourced claim", "citations": []},
			{"statement": "Out of range claim", "citations": [99]}
		],
		"reasoning": ["inference"],
		"assumptions": []
	}`}
	g := newGen(t, p, nil)
	ans, err := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "code", 1, 2, "")))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(ans.Facts) != 1 || ans.Facts[0].Statement != "Grounded claim" {
		t.Fatalf("unsourced/out-of-range facts not dropped: %+v", ans.Facts)
	}
	if strings.Contains(ans.Text, "Unsourced claim") || strings.Contains(ans.Text, "Out of range claim") {
		t.Fatalf("unsourced claim leaked into answer text:\n%s", ans.Text)
	}
}

// TestAnswer_MarksUnconfirmedAssumptionsExplicitly covers AC-022.
func TestAnswer_MarksUnconfirmedAssumptionsExplicitly(t *testing.T) {
	p := &fakeProvider{content: `{
		"facts": [{"statement": "Grounded", "citations": [1]}],
		"reasoning": [],
		"assumptions": ["The retry policy uses exponential backoff"]
	}`}
	g := newGen(t, p, nil)
	ans, err := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "code", 1, 2, "")))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(ans.Assumptions) != 1 {
		t.Fatalf("want 1 assumption, got %d", len(ans.Assumptions))
	}
	if !strings.Contains(ans.Text, "exponential backoff (unconfirmed)") {
		t.Fatalf("assumption not labelled unconfirmed:\n%s", ans.Text)
	}
}

// TestGenerate_InsufficientEvidenceNoLLMCall covers AC-017/AC-023/AC-024: when the
// read path flags insufficient evidence, no LLM call is made and the response
// states it cannot confirm — no fabrication.
func TestGenerate_InsufficientEvidenceNoLLMCall(t *testing.T) {
	p := &fakeProvider{content: `{"facts":[{"statement":"x","citations":[1]}]}`}
	g := newGen(t, p, nil)
	in := inputWith(chunk("c1", "f.go", "code", 1, 2, ""))
	in.InsufficientEvidence = true
	ans, err := g.Generate(context.Background(), in)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if p.callCount() != 0 {
		t.Fatalf("LLM must not be called on insufficient evidence; calls=%d", p.callCount())
	}
	if !ans.InsufficientEvidence {
		t.Fatalf("answer should flag insufficient evidence")
	}
	if len(ans.Citations) != 0 {
		t.Fatalf("insufficient answer must carry no citations")
	}
	low := strings.ToLower(ans.Text)
	if !strings.Contains(low, "cannot confirm") && !strings.Contains(low, "insufficient") {
		t.Fatalf("insufficient answer lacks explicit statement:\n%s", ans.Text)
	}
}

// TestGenerate_EmptyContextIsInsufficient: no chunks => insufficient, no LLM call.
func TestGenerate_EmptyContextIsInsufficient(t *testing.T) {
	p := &fakeProvider{content: `{}`}
	g := newGen(t, p, nil)
	ans, err := g.Generate(context.Background(), inputWith())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if p.callCount() != 0 || !ans.InsufficientEvidence {
		t.Fatalf("empty context should short-circuit to insufficient (calls=%d, flag=%v)", p.callCount(), ans.InsufficientEvidence)
	}
}

// TestGenerate_NoCitationsDowngradesToInsufficient covers INV-009: a model answer
// whose facts cannot be grounded is not emitted as a confident answer.
func TestGenerate_NoCitationsDowngradesToInsufficient(t *testing.T) {
	p := &fakeProvider{content: `{
		"facts": [{"statement": "ungrounded", "citations": []}],
		"reasoning": ["just a guess"],
		"assumptions": []
	}`}
	g := newGen(t, p, nil)
	ans, err := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "code", 1, 2, "")))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !ans.InsufficientEvidence || len(ans.Citations) != 0 {
		t.Fatalf("answer with no grounding must downgrade to insufficient: %+v", ans)
	}
}

// TestGenerate_LLMUnavailablePropagates covers AC-018: a provider outage yields a
// typed UnavailableError and no confident answer.
func TestGenerate_LLMUnavailablePropagates(t *testing.T) {
	p := &fakeProvider{err: &UnavailableError{Status: 503, Body: "down"}}
	g := newGen(t, p, nil)
	_, err := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "code", 1, 2, "")))
	var ue *UnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("want *UnavailableError, got %v", err)
	}
}

// TestGenerate_UnparseableOutputDowngrades: a model that returns prose (not JSON)
// must not leak unsourced text; it downgrades to insufficient.
func TestGenerate_UnparseableOutputDowngrades(t *testing.T) {
	p := &fakeProvider{content: "Sure! The answer is definitely in foo.go (which does not exist)."}
	g := newGen(t, p, nil)
	ans, err := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "code", 1, 2, "")))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !ans.InsufficientEvidence {
		t.Fatalf("unparseable output must downgrade to insufficient, got: %s", ans.Text)
	}
	if strings.Contains(ans.Text, "foo.go") {
		t.Fatalf("hallucinated content leaked: %s", ans.Text)
	}
}

// TestGenerate_TelemetryAndCost: token count and cost are surfaced on a confident
// answer.
func TestGenerate_TelemetryAndCost(t *testing.T) {
	p := &fakeProvider{resp: CompletionResponse{
		Content:          `{"facts":[{"statement":"x","citations":[1]}]}`,
		Model:            "fake-model",
		PromptTokens:     1000,
		CompletionTokens: 1000,
	}}
	g := newGen(t, p, nil)
	ans, err := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "code", 1, 2, "")))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if ans.TokenCount != 2000 {
		t.Fatalf("token count = %d, want 2000", ans.TokenCount)
	}
	// 1000/1000*0.01 + 1000/1000*0.03 = 0.04
	if ans.CostUSD < 0.039 || ans.CostUSD > 0.041 {
		t.Fatalf("cost = %f, want ~0.04", ans.CostUSD)
	}
}
