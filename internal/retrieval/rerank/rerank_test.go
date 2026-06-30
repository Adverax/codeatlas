package rerank

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// fakeReranker is a test double for the EXT-004 Reranker port. It either returns a
// deterministic relevance-scored re-ordering (via score) or a forced error/delay so
// the fallback and budget paths can be exercised without a live provider.
type fakeReranker struct {
	// score ranks a candidate against the question; higher sorts first. When nil the
	// candidates are returned unchanged.
	score func(question string, h search.ChunkHit) float64
	// err, when non-nil, is returned instead of a result (simulates EXT-004 failure).
	err error
	// delay blocks the call so the Stage budget/timeout can trigger.
	delay time.Duration
	// calls counts invocations (to assert the stage did/skipped the call).
	calls int
}

func (f *fakeReranker) Rerank(ctx context.Context, req Request) ([]search.ChunkHit, error) {
	f.calls++
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.delay):
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	out := append([]search.ChunkHit(nil), req.Candidates...)
	if f.score != nil {
		sort.SliceStable(out, func(i, j int) bool {
			return f.score(req.Question, out[i]) > f.score(req.Question, out[j])
		})
	}
	return out, nil
}

// recordingObserver captures Reranking latency observations.
type recordingObserver struct {
	calls    int
	lastProj string
	last     time.Duration
}

func (o *recordingObserver) Reranking(_ context.Context, projectID string, latency time.Duration) {
	o.calls++
	o.lastProj = projectID
	o.last = latency
}

func ids(hits []search.ChunkHit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.ChunkID
	}
	return out
}

// handlerRelevanceScore is a stand-in cross-encoder relevance signal for an HTTP
// handler question: Go files and handler-named symbols/paths score high; generic
// utility files that only matched low-signal keywords score low.
func handlerRelevanceScore(_ string, h search.ChunkHit) float64 {
	var s float64
	if h.Language == "go" {
		s += 2
	}
	hay := strings.ToLower(h.FilePath + " " + h.SymbolName + " " + h.Content)
	if strings.Contains(hay, "handler") || strings.Contains(hay, "http") {
		s += 5
	}
	if strings.Contains(hay, "util") {
		s -= 3
	}
	return s
}

// AC-034: reranking elevates higher-relevance chunks. Given 20 candidates for an
// HTTP-handler question, the top-5 after reranking must contain the handler-related
// Go files above the generic utility files that matched on low-signal keywords.
func TestReranking_ElevatesHigherRelevanceChunks(t *testing.T) {
	t.Parallel()

	// Build 20 candidates: 5 handler Go files placed LOW in the raw hybrid order
	// (they matched on weak vector signal), 15 generic utility files placed high.
	var hits []search.ChunkHit
	for i := 0; i < 15; i++ {
		hits = append(hits, search.ChunkHit{
			ChunkID:  "util-" + string(rune('a'+i)),
			FilePath: "pkg/util/strings_util.go",
			Language: "go",
			Content:  "// generic string utility helpers; matched keyword 'request'",
			Score:    0.9 - float64(i)*0.01,
		})
	}
	for i := 0; i < 5; i++ {
		hits = append(hits, search.ChunkHit{
			ChunkID:    "handler-" + string(rune('a'+i)),
			FilePath:   "internal/api/http_handler.go",
			SymbolName: "ServeHTTP",
			Language:   "go",
			Content:    "func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { ... }",
			Score:      0.4 - float64(i)*0.01,
		})
	}

	stage := NewStage(&fakeReranker{score: handlerRelevanceScore}, nil, nil, Options{})
	got := stage.Apply(context.Background(), "proj-1", "how are Go HTTP handlers wired?", hits)

	if len(got) != len(hits) {
		t.Fatalf("Apply dropped chunks: got %d, want %d", len(got), len(hits))
	}
	top5 := got[:5]
	handlers := 0
	for _, h := range top5 {
		if strings.HasPrefix(h.ChunkID, "handler-") {
			handlers++
		}
	}
	if handlers != 5 {
		t.Fatalf("top-5 after reranking = %v; want all 5 handler chunks elevated above utility files", ids(top5))
	}
}

// AC-035: graceful degradation on provider failure. When the reranker returns an
// error, Apply falls back to the raw hybrid order unchanged (no error surfaced).
func TestReranking_GracefulDegradationOnProviderFailure(t *testing.T) {
	t.Parallel()

	hits := []search.ChunkHit{
		{ChunkID: "a", Score: 0.9},
		{ChunkID: "b", Score: 0.5},
		{ChunkID: "c", Score: 0.1},
	}
	rr := &fakeReranker{err: errors.New("EXT-004 unreachable")}
	obs := &recordingObserver{}
	stage := NewStage(rr, obs, nil, Options{})

	got := stage.Apply(context.Background(), "proj-1", "q", hits)

	if want := ids(hits); !equal(ids(got), want) {
		t.Fatalf("fallback order = %v, want raw hybrid order %v", ids(got), want)
	}
	if rr.calls != 1 {
		t.Fatalf("reranker calls = %d, want 1 (attempted then fell back)", rr.calls)
	}
	if obs.calls != 0 {
		t.Fatalf("latency observed %d times on failure; want 0 (only successful reranks are recorded)", obs.calls)
	}
}

// AC-035 (integration-style): EXT-004 unreachable via the real REST adapter pointed
// at a closed endpoint. The pipeline degrades to raw hybrid order, no 5xx escapes.
func TestReranking_GracefulDegradationOnUnreachableProvider(t *testing.T) {
	t.Parallel()

	// A server we immediately close, so the dial is refused (provider unreachable).
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()

	rr, err := NewRESTReranker(RESTOptions{Endpoint: url, Model: "rerank-test", MaxRetries: 1, Backoff: time.Millisecond})
	if err != nil {
		t.Fatalf("NewRESTReranker: %v", err)
	}
	stage := NewStage(rr, &recordingObserver{}, nil, Options{Budget: time.Second})

	hits := []search.ChunkHit{{ChunkID: "a", Score: 0.9}, {ChunkID: "b", Score: 0.4}}
	got := stage.Apply(context.Background(), "proj-1", "q", hits)
	if !equal(ids(got), ids(hits)) {
		t.Fatalf("unreachable-provider fallback = %v, want raw order %v", ids(got), ids(hits))
	}
}

// Absent reranker: a nil Reranker (no EXT-004 configured) leaves the raw order
// unchanged and never calls out.
func TestReranking_AbsentRerankerKeepsRawOrder(t *testing.T) {
	t.Parallel()

	hits := []search.ChunkHit{{ChunkID: "a"}, {ChunkID: "b"}, {ChunkID: "c"}}

	for _, tc := range []struct {
		name  string
		stage *Stage
	}{
		{"nil stage", nil},
		{"nil reranker", NewStage(nil, nil, nil, Options{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.stage.Apply(context.Background(), "proj-1", "q", hits)
			if !equal(ids(got), ids(hits)) {
				t.Fatalf("absent reranker changed order: %v, want %v", ids(got), ids(hits))
			}
		})
	}
}

// Over-budget: a reranker slower than the Stage budget is cancelled and falls back
// to the raw order (NFR-004 hard timeout enforced).
func TestReranking_OverBudgetFallsBack(t *testing.T) {
	t.Parallel()

	hits := []search.ChunkHit{{ChunkID: "a"}, {ChunkID: "b"}}
	rr := &fakeReranker{delay: 200 * time.Millisecond, score: func(string, search.ChunkHit) float64 { return 0 }}
	stage := NewStage(rr, &recordingObserver{}, nil, Options{Budget: 20 * time.Millisecond})

	start := time.Now()
	got := stage.Apply(context.Background(), "proj-1", "q", hits)
	if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
		t.Fatalf("Apply did not honour the budget: took %s", elapsed)
	}
	if !equal(ids(got), ids(hits)) {
		t.Fatalf("over-budget fallback = %v, want raw order %v", ids(got), ids(hits))
	}
}

// A malformed reranker response (wrong candidate count) is rejected in favour of the
// raw order so no chunk is lost or duplicated.
func TestReranking_MalformedResponseFallsBack(t *testing.T) {
	t.Parallel()

	hits := []search.ChunkHit{{ChunkID: "a"}, {ChunkID: "b"}, {ChunkID: "c"}}
	rr := rerankerFunc(func(_ context.Context, req Request) ([]search.ChunkHit, error) {
		return req.Candidates[:1], nil // drops candidates
	})
	stage := NewStage(rr, &recordingObserver{}, nil, Options{})
	got := stage.Apply(context.Background(), "proj-1", "q", hits)
	if !equal(ids(got), ids(hits)) {
		t.Fatalf("malformed-response fallback = %v, want raw order %v", ids(got), ids(hits))
	}
}

// MaxCandidates: only the top-N are reranked; the overflow tail keeps its raw order
// and is appended after the reranked head.
func TestReranking_CapsCandidatesAndKeepsOverflow(t *testing.T) {
	t.Parallel()

	var hits []search.ChunkHit
	for i := 0; i < 6; i++ {
		hits = append(hits, search.ChunkHit{ChunkID: string(rune('a' + i)), Score: float64(6 - i)})
	}
	// Reverse the candidates it is given.
	rr := rerankerFunc(func(_ context.Context, req Request) ([]search.ChunkHit, error) {
		out := append([]search.ChunkHit(nil), req.Candidates...)
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		return out, nil
	})
	stage := NewStage(rr, &recordingObserver{}, nil, Options{MaxCandidates: 3})
	got := stage.Apply(context.Background(), "proj-1", "q", hits)

	// Head: first 3 reversed (c,b,a); tail: original d,e,f unchanged.
	want := []string{"c", "b", "a", "d", "e", "f"}
	if !equal(ids(got), want) {
		t.Fatalf("capped rerank = %v, want %v", ids(got), want)
	}
}

// On success the Stage records the reranking latency through the Observer (NFR-009).
func TestReranking_RecordsLatencyOnSuccess(t *testing.T) {
	t.Parallel()

	hits := []search.ChunkHit{{ChunkID: "a"}, {ChunkID: "b"}}
	obs := &recordingObserver{}
	stage := NewStage(&fakeReranker{}, obs, nil, Options{})
	stage.Apply(context.Background(), "proj-9", "q", hits)

	if obs.calls != 1 {
		t.Fatalf("latency observations = %d, want 1", obs.calls)
	}
	if obs.lastProj != "proj-9" {
		t.Fatalf("observed project = %q, want proj-9", obs.lastProj)
	}
}

// TestReranking_DuplicatePermutationFallsBack asserts that a right-sized but
// duplicated result (same chunk IDs repeated, missing others) is rejected in favour
// of the raw order — no chunk is dropped or duplicated even if a future buggy port
// returns such a response (defence-in-depth, INV-009).
func TestReranking_DuplicatePermutationFallsBack(t *testing.T) {
	t.Parallel()

	hits := []search.ChunkHit{{ChunkID: "a"}, {ChunkID: "b"}, {ChunkID: "c"}}
	// Right size but "a" appears three times; "b" and "c" are absent.
	rr := rerankerFunc(func(_ context.Context, req Request) ([]search.ChunkHit, error) {
		return []search.ChunkHit{{ChunkID: "a"}, {ChunkID: "a"}, {ChunkID: "a"}}, nil
	})
	obs := &recordingObserver{}
	stage := NewStage(rr, obs, nil, Options{})
	got := stage.Apply(context.Background(), "proj-1", "q", hits)
	if !equal(ids(got), ids(hits)) {
		t.Fatalf("duplicate-permutation fallback = %v, want raw order %v", ids(got), ids(hits))
	}
	if obs.calls != 0 {
		t.Fatalf("latency observed %d times on invalid permutation; want 0 (fallback path)", obs.calls)
	}
}

// rerankerFunc adapts a function to the Reranker port.
type rerankerFunc func(ctx context.Context, req Request) ([]search.ChunkHit, error)

func (f rerankerFunc) Rerank(ctx context.Context, req Request) ([]search.ChunkHit, error) {
	return f(ctx, req)
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
