package generation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// slowProvider blocks until either its delay elapses or the (budget-bounded) ctx is
// cancelled, modelling a slow EXT-002 provider for the NFR-002 budget test.
type slowProvider struct {
	delay time.Duration
	resp  CompletionResponse
}

func (s *slowProvider) Complete(ctx context.Context, _ CompletionRequest) (CompletionResponse, error) {
	select {
	case <-ctx.Done():
		return CompletionResponse{}, &UnavailableError{Body: ctx.Err().Error()}
	case <-time.After(s.delay):
		return s.resp, nil
	}
}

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

// TestInsufficientEvidence_ExplicitStatement covers INV-010/AC-017/AC-023/AC-024:
// when retrieved evidence is below the sufficiency threshold (or the read path flags
// InsufficientEvidence), the answer carries an EXPLICIT "cannot confirm from the
// indexed sources" statement (InsufficientEvidence=true, no fabricated facts), and
// NO LLM call is made.
func TestInsufficientEvidence_ExplicitStatement(t *testing.T) {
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

// TestInsufficientEvidence_NoHallucinationUnderPressure is the adversarial
// no-hallucination case (INV-010/FR-008): given an LLM that returns confident
// prose with facts citing non-existent chunk indices (or unparseable output that
// cannot be grounded), the assembled answer does NOT surface those as facts — it
// downgrades to insufficient-evidence so no hallucinated/unsourced claim escapes.
func TestInsufficientEvidence_NoHallucinationUnderPressure(t *testing.T) {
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

// TestGenerate_AnswerBudgetBounded covers NFR-002: the generator wraps the whole
// answer path in a single budget deadline, so a slow provider is aborted at the
// budget and Generate never exceeds it (even before per-attempt retries).
func TestGenerate_AnswerBudgetBounded(t *testing.T) {
	p := &slowProvider{delay: 5 * time.Second} // far exceeds the budget
	g, err := New(p, nil, nil, nil, Options{Model: "fake-model", Budget: 120 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	start := time.Now()
	_, gerr := g.Generate(context.Background(), inputWith(chunk("c1", "f.go", "code", 1, 2, "")))
	elapsed := time.Since(start)

	var ue *UnavailableError
	if !errors.As(gerr, &ue) {
		t.Fatalf("want *UnavailableError when the budget aborts a slow provider, got %v", gerr)
	}
	if elapsed > 120*time.Millisecond+250*time.Millisecond {
		t.Fatalf("answer path %s exceeded the NFR-002 budget", elapsed)
	}
}

// TestGenerate_MaskRedactsBasicAuthURL covers the ingestion-parity basic-auth-url
// gap (F-002/NFR-005): a credentialed URL embedded in a chunk is redacted before it
// reaches the EXT-002 payload under the mask policy.
func TestGenerate_MaskRedactsBasicAuthURL(t *testing.T) {
	p := &fakeProvider{content: `{"facts":[{"statement":"clones the repo","citations":[1]}]}`}
	g := newGen(t, p, fixedPolicy{p: PolicyMask})

	in := inputWith(chunk("c1", "internal/git/clone.go",
		"remote := \"https://user:s3cr3t@host/x\"", 1, 5, "clone"))
	if _, err := g.Generate(context.Background(), in); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	for _, m := range p.lastReq.Messages {
		if strings.Contains(m.Content, "s3cr3t") || strings.Contains(m.Content, "user:s3cr3t") {
			t.Fatalf("basic-auth credentials reached the EXT-002 payload (NFR-005 breach): %q", m.Content)
		}
	}
}

// TestGenerate_GroundingInvariantProperty is the property test for INV-009/INV-010
// (F-003): for a deterministically varied space of LLM answers (fact count, citation
// indices incl. out-of-range/empty/duplicate, reasoning/assumptions presence) and a
// small set of retrieved chunks, the assembled Answer ALWAYS satisfies one of:
//   - every Fact carries >=1 citation that resolves to a real retrieved chunk AND
//     the answer is not flagged insufficient (INV-009), OR
//   - InsufficientEvidence == true with NO fabricated facts and NO citations (INV-010).
func TestGenerate_GroundingInvariantProperty(t *testing.T) {
	for seed := 0; seed < 240; seed++ {
		seed := seed
		nChunks := seed % 4         // 0..3 (0 exercises the empty-context path)
		nFacts := (seed / 4) % 4    // 0..3
		chunks := make([]assembly.ContextChunk, 0, nChunks)
		ids := make(map[string]bool, nChunks)
		for i := 0; i < nChunks; i++ {
			id := fmt.Sprintf("c%d", i+1)
			ids[id] = true
			chunks = append(chunks, chunk(id, fmt.Sprintf("f%d.go", i+1), "code", 1, 2, ""))
		}

		type pFact struct {
			Statement string `json:"statement"`
			Citations []int  `json:"citations"`
		}
		type pAns struct {
			Facts       []pFact  `json:"facts"`
			Reasoning   []string `json:"reasoning"`
			Assumptions []string `json:"assumptions"`
		}
		var ans pAns
		for j := 0; j < nFacts; j++ {
			f := pFact{Statement: fmt.Sprintf("fact-%d-%d", seed, j)}
			valid := (j % maxInt(nChunks, 1)) + 1 // a 1-based index into chunks (valid iff nChunks>0)
			switch (seed + j) % 5 {
			case 0:
				f.Citations = nil // empty
			case 1:
				f.Citations = []int{99} // out of range
			case 2:
				f.Citations = []int{valid}
			case 3:
				f.Citations = []int{valid, valid} // duplicate
			case 4:
				f.Citations = []int{99, valid, -1} // mix incl. invalid
			}
			ans.Facts = append(ans.Facts, f)
		}
		if seed%2 == 0 {
			ans.Reasoning = []string{"some inference"}
		}
		if seed%3 == 0 {
			ans.Assumptions = []string{"some assumption"}
		}
		body, err := json.Marshal(ans)
		if err != nil {
			t.Fatalf("seed %d: marshal: %v", seed, err)
		}

		p := &fakeProvider{content: string(body)}
		g := newGen(t, p, nil)
		got, gerr := g.Generate(context.Background(), inputWith(chunks...))
		if gerr != nil {
			t.Fatalf("seed %d: Generate: %v", seed, gerr)
		}

		if got.InsufficientEvidence {
			// INV-010: insufficient => no fabricated facts, no citations.
			if len(got.Facts) != 0 {
				t.Fatalf("seed %d: insufficient answer carries %d facts", seed, len(got.Facts))
			}
			if len(got.Citations) != 0 {
				t.Fatalf("seed %d: insufficient answer carries %d citations", seed, len(got.Citations))
			}
			continue
		}
		// INV-009: a confident answer => >=1 citation and every fact resolves.
		if len(got.Citations) == 0 {
			t.Fatalf("seed %d: confident answer has no citations (INV-009)", seed)
		}
		for _, f := range got.Facts {
			if len(f.Citations) == 0 {
				t.Fatalf("seed %d: fact %q has no citation (INV-009)", seed, f.Statement)
			}
			for _, c := range f.Citations {
				if !ids[c.ChunkID] {
					t.Fatalf("seed %d: fact cites unknown chunk %q (not a retrieved chunk)", seed, c.ChunkID)
				}
			}
		}
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
