package assembly

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// fixedCounter counts one token per word so budgets in the tests are exact and
// independent of the character heuristic.
func wordCounter(s string) int {
	if strings.TrimSpace(s) == "" {
		return 0
	}
	return len(strings.Fields(s))
}

// makeHit builds a ChunkHit whose content is n single-token "words".
func makeHit(id string, tokens int, score float64) search.ChunkHit {
	words := make([]string, tokens)
	for i := range words {
		words[i] = "w"
	}
	return search.ChunkHit{
		ChunkID:    id,
		FilePath:   "internal/auth/auth.go",
		StartLine:  10,
		EndLine:    10 + tokens,
		SymbolName: "Authenticate",
		SnapshotID: "snap-1",
		CommitHash: "abc123",
		Content:    strings.Join(words, " "),
		Score:      score,
	}
}

// TestContextAssembly_RespectsTokenBudget covers AC-037: with a 4000-token budget,
// the assembled context contains at most the top-K chunks the budget allows and
// every entry carries the citation metadata (file_path, line_range, symbol_name,
// snapshot_id).
func TestContextAssembly_RespectsTokenBudget(t *testing.T) {
	const budget = 4000
	// 100 reranked chunks of 100 tokens each: only 40 fit in 4000 tokens.
	hits := make([]search.ChunkHit, 100)
	for i := range hits {
		hits[i] = makeHit("c"+string(rune('A'+i%26)), 100, 1.0-float64(i)*0.001)
	}

	a := New(Options{MaxTokens: budget, MaxChunks: 1000, CountTokens: wordCounter})
	got := a.Assemble(hits, 0)

	if got.TotalTokens > budget {
		t.Fatalf("TotalTokens=%d exceeds budget=%d", got.TotalTokens, budget)
	}
	if len(got.Chunks) != 40 {
		t.Fatalf("admitted %d chunks; want 40 (4000/100)", len(got.Chunks))
	}
	if !got.Truncated {
		t.Errorf("expected Truncated=true when chunks were dropped")
	}
	// Every admitted entry must carry citation metadata (AC-037).
	for i, c := range got.Chunks {
		if c.FilePath == "" {
			t.Errorf("chunk %d missing file_path", i)
		}
		if c.StartLine == 0 || c.EndLine == 0 {
			t.Errorf("chunk %d missing line_range (%d-%d)", i, c.StartLine, c.EndLine)
		}
		if c.SymbolName == "" {
			t.Errorf("chunk %d missing symbol_name", i)
		}
		if c.SnapshotID == "" {
			t.Errorf("chunk %d missing snapshot_id", i)
		}
	}
}

// TestContextAssembly_NeverExceedsTokenLimit covers AC-038 as a property: for any
// project size (chunk count), any per-chunk size, and any budget/chunk ceiling, the
// assembled context never exceeds MaxTokens and never exceeds MaxChunks. This is
// the FR-013 hard constraint that the LLM prompt is bounded regardless of project
// size.
func TestContextAssembly_NeverExceedsTokenLimit(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for iter := 0; iter < 500; iter++ {
		maxTokens := 1 + rng.Intn(8000)
		maxChunks := 1 + rng.Intn(60)
		n := rng.Intn(50000 / 100) // up to ~500 chunks; "50 000 chunks total" scale
		reserved := rng.Intn(maxTokens + 100)

		hits := make([]search.ChunkHit, n)
		for i := range hits {
			hits[i] = makeHit("c", 1+rng.Intn(300), rng.Float64())
		}

		a := New(Options{MaxTokens: maxTokens, MaxChunks: maxChunks, CountTokens: wordCounter})
		got := a.Assemble(hits, reserved)

		if got.TotalTokens > maxTokens {
			t.Fatalf("iter %d: TotalTokens=%d > MaxTokens=%d", iter, got.TotalTokens, maxTokens)
		}
		if len(got.Chunks) > maxChunks {
			t.Fatalf("iter %d: admitted %d chunks > MaxChunks=%d", iter, len(got.Chunks), maxChunks)
		}
		// The sum of admitted chunk tokens plus reserved must equal TotalTokens
		// (no accounting drift), unless conversation budget alone exhausted it.
		sum := reserved
		for _, c := range got.Chunks {
			sum += c.Tokens
		}
		if reserved < maxTokens && sum != got.TotalTokens {
			t.Fatalf("iter %d: token accounting drift: sum=%d TotalTokens=%d", iter, sum, got.TotalTokens)
		}
	}
}

// TestContextAssembly_DefaultsApplied verifies the zero Options yields the
// documented defaults.
func TestContextAssembly_DefaultsApplied(t *testing.T) {
	a := New(Options{})
	if a.maxTokens != DefaultMaxContextTokens {
		t.Errorf("maxTokens=%d want %d", a.maxTokens, DefaultMaxContextTokens)
	}
	if a.maxChunks != DefaultMaxContextChunks {
		t.Errorf("maxChunks=%d want %d", a.maxChunks, DefaultMaxContextChunks)
	}
	if a.count == nil {
		t.Error("default token counter not set")
	}
}

// TestContextAssembly_ReservedBudgetCrowdsOutChunks verifies FR-023 interaction:
// conversation-context tokens reduce the budget available to chunks so the combined
// prompt stays within MaxTokens.
func TestContextAssembly_ReservedBudgetCrowdsOutChunks(t *testing.T) {
	hits := []search.ChunkHit{makeHit("a", 50, 0.9), makeHit("b", 50, 0.8)}
	a := New(Options{MaxTokens: 60, MaxChunks: 10, CountTokens: wordCounter})

	got := a.Assemble(hits, 30) // 30 reserved + 50 first chunk = 80 > 60
	if len(got.Chunks) != 0 {
		t.Fatalf("expected 0 chunks (reserved 30 + 50 > 60), got %d", len(got.Chunks))
	}
	if got.TotalTokens > 60 {
		t.Errorf("TotalTokens=%d exceeds budget", got.TotalTokens)
	}
	if !got.Truncated {
		t.Error("expected Truncated=true")
	}
}
