package search

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestRRFContribution verifies the Reciprocal Rank Fusion math (the single source of
// truth mirrored by hybridSQL): weight/(rrfK+rank) for a 1-based rank, 0 for an
// absent side (rank<=0), monotonically decreasing in rank, and defaulting rrfK when
// non-positive.
func TestRRFContribution(t *testing.T) {
	const eps = 1e-12
	tests := []struct {
		name   string
		weight float64
		rank   int
		rrfK   int
		want   float64
	}{
		{"vector_default_rank1", 0.6, 1, 60, 0.6 / 61},
		{"keyword_default_rank1", 0.4, 1, 60, 0.4 / 61},
		{"identifier_keyword_rank1", 0.7, 1, 60, 0.7 / 61},
		{"deeper_rank_smaller", 0.6, 5, 60, 0.6 / 65},
		{"absent_side_is_zero", 0.6, 0, 60, 0},
		{"negative_rank_is_zero", 0.6, -3, 60, 0},
		{"nonpositive_rrfk_defaults", 0.6, 1, 0, 0.6 / float64(defaultRRFK+1)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := rrfContribution(tc.weight, tc.rank, tc.rrfK)
			if math.Abs(got-tc.want) > eps {
				t.Fatalf("rrfContribution(%v,%d,%d) = %v; want %v", tc.weight, tc.rank, tc.rrfK, got, tc.want)
			}
		})
	}

	// Monotonicity: a better (lower) rank always contributes more.
	if rrfContribution(0.6, 1, 60) <= rrfContribution(0.6, 2, 60) {
		t.Fatalf("rank 1 must contribute more than rank 2")
	}
}

// TestCombineScores_Weighting is the named AC test (FR-011 configurable hybrid
// scoring weights). The hybrid scorer combines the vector and keyword sides with
// a configurable weight α (vector) / 1-α (keyword); the combination is implemented
// as Reciprocal Rank Fusion (the cycle-1-approved replacement for the raw linear
// blend), so this asserts the WEIGHTING behaviour over rrfContribution: a higher
// side weight yields a higher fused contribution at the same rank, and the two
// sides sum per their weights.
func TestCombineScores_Weighting(t *testing.T) {
	const eps = 1e-12
	// At equal rank, the side with the higher weight contributes more.
	if rrfContribution(0.6, 1, defaultRRFK) <= rrfContribution(0.4, 1, defaultRRFK) {
		t.Fatalf("vector weight 0.6 must out-contribute keyword weight 0.4 at equal rank")
	}
	// Identifier queries raise the keyword weight (0.7 > 0.3), so the keyword side
	// dominates an equal-rank vector side.
	if rrfContribution(0.7, 1, defaultRRFK) <= rrfContribution(0.3, 1, defaultRRFK) {
		t.Fatalf("identifier keyword weight 0.7 must out-contribute vector weight 0.3 at equal rank")
	}
	// A chunk matching BOTH sides fuses the two weighted contributions; with α=0.6
	// a rank-1/rank-1 chunk scores 0.6/(k+1) + 0.4/(k+1) = 1/(k+1).
	both := rrfContribution(0.6, 1, defaultRRFK) + rrfContribution(0.4, 1, defaultRRFK)
	if math.Abs(both-1.0/float64(defaultRRFK+1)) > eps {
		t.Fatalf("two-sided fusion = %v; want %v", both, 1.0/float64(defaultRRFK+1))
	}
}

// TestPgVectorStore_FTSAbsentFallsBackToVectorOnly is the migrate-after-deploy
// degradation guard: when the content_tsv column is absent the store must NOT run
// the hybrid path (which would reference content_tsv and error with SQLSTATE 42703),
// and the probe result is cached so the warning is emitted only once.
func TestPgVectorStore_FTSAbsentFallsBackToVectorOnly(t *testing.T) {
	var probes int
	s := &PgVectorStore{
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		ftsProbe: func(context.Context) (bool, error) { probes++; return false, nil },
	}

	// Column absent → hasFTS is false even with a keyword query, so chooseHybrid
	// selects the vector-only path (no content_tsv reference, no error).
	if got := s.hasFTS(context.Background()); got {
		t.Fatalf("hasFTS = true; want false when content_tsv is absent")
	}
	if chooseHybrid("reconcilePayments", s.hasFTS(context.Background())) {
		t.Fatalf("chooseHybrid = true with FTS absent; must fall back to vector-only")
	}

	// Probe is cached after the first success: it runs exactly once across calls
	// (one-time warning, no per-query probe storm).
	_ = s.hasFTS(context.Background())
	if probes != 1 {
		t.Fatalf("ftsProbe ran %d times; want 1 (cached after first probe)", probes)
	}

	// Present → hybrid path is selected for a keyword query.
	sp := &PgVectorStore{
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		ftsProbe: func(context.Context) (bool, error) { return true, nil },
	}
	if !chooseHybrid("reconcilePayments", sp.hasFTS(context.Background())) {
		t.Fatalf("chooseHybrid = false with FTS present and keyword query; want hybrid")
	}
	// Empty keyword query is always vector-only regardless of FTS.
	if chooseHybrid("   ", sp.hasFTS(context.Background())) {
		t.Fatalf("chooseHybrid = true for empty query text; want vector-only")
	}
}

// TestPgVectorStore_FTSProbeFailureBackoff is the outage log-spam guard (fix 4): a
// FAILING capability probe is negative-cached for ftsProbeBackoff — within that
// window the store does NOT re-probe and does NOT re-emit the WARNING — but the
// failure is NOT cached permanently: once the window elapses the next query re-probes
// (so a recovered DB is picked up).
func TestPgVectorStore_FTSProbeFailureBackoff(t *testing.T) {
	var probes int
	var buf bytes.Buffer
	now := time.Unix(1_000_000, 0)
	s := &PgVectorStore{
		logger:   slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})),
		ftsProbe: func(context.Context) (bool, error) { probes++; return false, errors.New("db down") },
		now:      func() time.Time { return now },
	}

	// First call: probe fails → vector-only, one WARNING.
	if s.hasFTS(context.Background()) {
		t.Fatalf("hasFTS = true on probe error; want false (degrade to vector-only)")
	}
	if probes != 1 {
		t.Fatalf("probes = %d after first call; want 1", probes)
	}
	if n := strings.Count(buf.String(), "probe failed"); n != 1 {
		t.Fatalf("warnings = %d after first failure; want 1", n)
	}

	// Within the backoff window: no re-probe, no new warning (outage does not spam).
	now = now.Add(ftsProbeBackoff - time.Second)
	if s.hasFTS(context.Background()) {
		t.Fatalf("hasFTS = true within backoff; want false")
	}
	if probes != 1 {
		t.Fatalf("probes = %d within backoff window; want 1 (negative-cached)", probes)
	}
	if n := strings.Count(buf.String(), "probe failed"); n != 1 {
		t.Fatalf("warnings = %d within backoff window; want 1 (suppressed)", n)
	}

	// After the window elapses: re-probe (transient error not permanently cached).
	now = now.Add(2 * time.Second)
	_ = s.hasFTS(context.Background())
	if probes != 2 {
		t.Fatalf("probes = %d after backoff elapsed; want 2 (re-probe)", probes)
	}
	if n := strings.Count(buf.String(), "probe failed"); n != 2 {
		t.Fatalf("warnings = %d after backoff elapsed; want 2", n)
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

// hybridFakeStore is an in-memory VectorStore that mirrors the production SQL's
// Reciprocal Rank Fusion: it RANKs chunks independently on each side — the vector
// side by the preset VectorScore (descending), the keyword side by whether the query
// token appears in the content — then fuses with the SAME rrfContribution helper and
// the α supplied by the engine. Because fusion is rank-based it does NOT depend on
// engineered score magnitudes, which is the AC-031/AC-032 property under test. It
// lets the identifier-precision behaviour be proven without Postgres (the card's
// "seeded/fake store" option).
type hybridFakeStore struct {
	chunks []ChunkHit // VectorScore preset as the chunk's true vector similarity
}

func (s *hybridFakeStore) SearchByVector(_ context.Context, q VectorQuery) ([]ChunkHit, error) {
	// Vector-only path: rank by preset VectorScore.
	if strings.TrimSpace(q.QueryText) == "" {
		out := make([]ChunkHit, len(s.chunks))
		copy(out, s.chunks)
		for i := range out {
			out[i].Score = out[i].VectorScore
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
		return truncate(out, q.TopK), nil
	}

	rrfK := q.RRFK
	if rrfK <= 0 {
		rrfK = defaultRRFK
	}
	alpha := q.VectorWeight
	token := strings.ToLower(strings.TrimSpace(q.QueryText))

	// Vector ranks: every chunk is ranked by descending preset similarity.
	vorder := make([]ChunkHit, len(s.chunks))
	copy(vorder, s.chunks)
	sort.SliceStable(vorder, func(i, j int) bool { return vorder[i].VectorScore > vorder[j].VectorScore })
	vectorRank := make(map[string]int, len(vorder))
	for i, c := range vorder {
		vectorRank[c.ChunkID] = i + 1 // 1-based
	}

	// Keyword ranks: only chunks whose content contains the token rank on the keyword
	// side, in iteration order (the fake's stand-in for ts_rank ordering).
	keywordRank := make(map[string]int, len(s.chunks))
	kr := 0
	for _, c := range s.chunks {
		if strings.Contains(strings.ToLower(c.Content), token) {
			kr++
			keywordRank[c.ChunkID] = kr
		}
	}

	out := make([]ChunkHit, 0, len(s.chunks))
	for _, c := range s.chunks {
		h := c
		h.VectorScore = rrfContribution(alpha, vectorRank[h.ChunkID], rrfK)
		h.KeywordScore = rrfContribution(1-alpha, keywordRank[h.ChunkID], rrfK)
		h.Score = h.VectorScore + h.KeywordScore
		out = append(out, h)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return truncate(out, q.TopK), nil
}

// truncate caps out at topK when topK is positive.
func truncate(out []ChunkHit, topK int) []ChunkHit {
	if topK > 0 && topK < len(out) {
		return out[:topK]
	}
	return out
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
