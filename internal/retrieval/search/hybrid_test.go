package search

import (
	"context"
	"math"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestCombineScores_Weighting verifies the FR-011/ADR-0013 weighted combination:
// it is a convex blend of the (normalised) vector and keyword scores, stays in
// [0,1] for in-range inputs, and clamps an out-of-range α.
func TestCombineScores_Weighting(t *testing.T) {
	const eps = 1e-9
	tests := []struct {
		name           string
		vScore, kScore float64
		vWeight        float64
		want           float64
	}{
		{"default_alpha_balances", 1.0, 0.0, 0.6, 0.6},
		{"default_alpha_keyword_only", 0.0, 1.0, 0.6, 0.4},
		{"identifier_alpha_favours_keyword", 0.1, 1.0, 0.3, 0.3*0.1 + 0.7*1.0},
		{"both_present", 0.8, 0.5, 0.6, 0.6*0.8 + 0.4*0.5},
		{"alpha_one_is_vector_only", 0.42, 0.99, 1.0, 0.42},
		{"alpha_zero_is_keyword_only", 0.42, 0.99, 0.0, 0.99},
		{"alpha_above_one_clamped", 0.5, 0.9, 1.5, 0.5},
		{"alpha_below_zero_clamped", 0.5, 0.9, -0.2, 0.9},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := combineScores(tc.vScore, tc.kScore, tc.vWeight)
			if math.Abs(got-tc.want) > eps {
				t.Fatalf("combineScores(%v,%v,%v) = %v; want %v", tc.vScore, tc.kScore, tc.vWeight, got, tc.want)
			}
			// Convexity: for in-range inputs the result never escapes [min,max] of the
			// two component scores.
			if tc.vWeight >= 0 && tc.vWeight <= 1 {
				lo := math.Min(tc.vScore, tc.kScore)
				hi := math.Max(tc.vScore, tc.kScore)
				if got < lo-eps || got > hi+eps {
					t.Fatalf("combined %v escaped component range [%v,%v]", got, lo, hi)
				}
			}
		})
	}
}

// TestIsIdentifierQuery classifies queries as exact identifiers vs natural language.
func TestIsIdentifierQuery(t *testing.T) {
	tests := []struct {
		query string
		want  bool
	}{
		{"reconcilePayments", true},
		{"PaymentWebhookHandler", true},
		{"RECONCILIATION_FAILED", true},
		{"ledger_entries", true},
		{"user_accounts", true},
		{"_private", true},
		{"How is error handling structured?", false},
		{"reconcile payments", false},
		{"", false},
		{"   ", false},
		{"two words", false},
		{"123abc", false}, // must start with a letter or underscore
		{"weird-name", false},
	}
	for _, tc := range tests {
		if got := isIdentifierQuery(tc.query); got != tc.want {
			t.Errorf("isIdentifierQuery(%q) = %v; want %v", tc.query, got, tc.want)
		}
	}
}

// TestRetrieval_IdentifierQueryIncreasesKeywordWeight is AC-032: a query that is a
// bare SQL table name raises the keyword weight above the default 0.4.
func TestRetrieval_IdentifierQueryIncreasesKeywordWeight(t *testing.T) {
	h := HybridConfig{}.normalized() // defaults: α=0.6 (keyword 0.4), identifier α=0.3 (keyword 0.7)

	defaultAlpha := h.vectorWeightFor("how are user accounts modelled")
	defaultKeywordWeight := 1 - defaultAlpha
	if math.Abs(defaultKeywordWeight-0.4) > 1e-9 {
		t.Fatalf("default keyword weight = %v; want 0.4", defaultKeywordWeight)
	}

	idAlpha := h.vectorWeightFor("user_accounts")
	idKeywordWeight := 1 - idAlpha
	if idKeywordWeight <= 0.4 {
		t.Fatalf("identifier keyword weight = %v; want > 0.4 (AC-032)", idKeywordWeight)
	}
	if idAlpha >= defaultAlpha {
		t.Fatalf("identifier α (%v) must be lower than default α (%v)", idAlpha, defaultAlpha)
	}
}

// hybridFakeStore is an in-memory VectorStore that mirrors the production SQL: it
// blends a per-chunk preset vector score with a keyword score (1.0 when the query
// token appears in the chunk content) using the SAME combineScores helper and the
// α supplied by the engine. It lets the identifier-precision behaviour be proven
// without Postgres (the card's "seeded/fake store" option).
type hybridFakeStore struct {
	chunks []ChunkHit // VectorScore preset as the chunk's true vector similarity
}

func (s *hybridFakeStore) SearchByVector(_ context.Context, q VectorQuery) ([]ChunkHit, error) {
	token := strings.ToLower(strings.TrimSpace(q.QueryText))
	out := make([]ChunkHit, 0, len(s.chunks))
	for _, c := range s.chunks {
		h := c
		h.KeywordScore = 0
		if token != "" && strings.Contains(strings.ToLower(c.Content), token) {
			h.KeywordScore = 1.0
		}
		if q.QueryText == "" {
			h.Score = h.VectorScore // vector-only path
		} else {
			h.Score = combineScores(h.VectorScore, h.KeywordScore, q.VectorWeight)
		}
		out = append(out, h)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if q.TopK > 0 && q.TopK < len(out) {
		out = out[:q.TopK]
	}
	return out, nil
}

// TestRetrieval_KeywordSearchFindsExactFunctionName is AC-031: a query for an exact
// function name surfaces the chunk that contains it in the top-3 EVEN WHEN that
// chunk has low vector similarity, and the keyword side is what contributed.
func TestRetrieval_KeywordSearchFindsExactFunctionName(t *testing.T) {
	// The target chunk has a deliberately LOW vector score; the distractors have
	// HIGH vector scores but do not mention the identifier.
	target := ChunkHit{ChunkID: "target", FilePath: "pay.go", Content: "func reconcilePayments(ctx) error { ... }", VectorScore: 0.12, SnapshotID: "s1"}
	store := &hybridFakeStore{chunks: []ChunkHit{target}}
	for i := 0; i < 10; i++ {
		store.chunks = append(store.chunks, ChunkHit{
			ChunkID:     "distractor",
			FilePath:    "other.go",
			Content:     "unrelated high-similarity content about billing flows",
			VectorScore: 0.85,
			SnapshotID:  "s1",
		})
	}

	eng, err := NewEngine(fakeEmbedder{dim: 8}, store, Options{TopK: 3, Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	hits, err := eng.Retrieve(context.Background(), Request{ProjectID: "p", QueryText: "reconcilePayments"})
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("no hits returned")
	}

	var found bool
	var rank int
	for i, h := range hits {
		if h.ChunkID == "target" {
			found = true
			rank = i
			if h.KeywordScore <= 0 {
				t.Errorf("target surfaced but KeywordScore=%v; keyword side must have contributed (AC-031)", h.KeywordScore)
			}
			break
		}
	}
	if !found {
		t.Fatalf("target chunk not in top-3 results: %+v", hits)
	}
	if rank != 0 {
		t.Errorf("target ranked %d; expected #1 once keyword weight dominates for an identifier query", rank)
	}

	// Control: with a NON-identifier (multi-word) query the keyword token no longer
	// matches the content and the high-vector distractors win — proving the
	// identifier-weight boost (not some artefact) is what surfaces the target.
	ctrl, err := eng.Retrieve(context.Background(), Request{ProjectID: "p", QueryText: "billing flows overview"})
	if err != nil {
		t.Fatalf("control Retrieve: %v", err)
	}
	if ctrl[0].ChunkID == "target" {
		t.Errorf("control query should not rank the low-similarity target first")
	}
}
