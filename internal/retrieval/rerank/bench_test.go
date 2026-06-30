package rerank

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// candidates builds n synthetic chunk hits in descending hybrid-score order.
func candidates(n int) []search.ChunkHit {
	hits := make([]search.ChunkHit, n)
	for i := 0; i < n; i++ {
		hits[i] = search.ChunkHit{
			ChunkID:  string(rune('a' + i%26)),
			FilePath: "pkg/file.go",
			Language: "go",
			Content:  "func Example() error { return nil } // candidate body for reranking",
			Score:    float64(n-i) / float64(n),
		}
	}
	return hits
}

// latencyReranker simulates a cross-encoder taking a fixed per-call latency, then
// returning the candidates re-scored.
func latencyReranker(d time.Duration) Reranker {
	return rerankerFunc(func(ctx context.Context, req Request) ([]search.ChunkHit, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(d):
		}
		out := append([]search.ChunkHit(nil), req.Candidates...)
		sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
		return out, nil
	})
}

// percentile returns the p-th percentile (0..1) of ds using nearest-rank.
func percentile(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), ds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	rank := int(p*float64(len(sorted))+0.5) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= len(sorted) {
		rank = len(sorted) - 1
	}
	return sorted[rank]
}

// AC-036 / AC-080 (NFR-004): reranking 50 candidates completes within the 2 s budget
// at p95. Run as a unit test so `go test ./...` enforces the budget without infra; a
// real benchmark (BenchmarkReranking) is provided alongside for profiling.
func TestReranking_p95LatencyWithin2s(t *testing.T) {
	t.Parallel()

	const budget = 2 * time.Second
	stage := NewStage(latencyReranker(5*time.Millisecond), &recordingObserver{}, nil, Options{Budget: budget})
	hits := candidates(50)

	const runs = 40
	samples := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		start := time.Now()
		got := stage.Apply(context.Background(), "proj-bench", "q", hits)
		samples = append(samples, time.Since(start))
		if len(got) != len(hits) {
			t.Fatalf("Apply dropped chunks: got %d, want %d", len(got), len(hits))
		}
	}
	if p95 := percentile(samples, 0.95); p95 > budget {
		t.Fatalf("p95 reranking latency = %s, want <= %s (NFR-004)", p95, budget)
	}
}

// BenchmarkReranking measures the Stage overhead over 50 candidates (profiling aid
// for AC-036 / AC-080).
func BenchmarkReranking(b *testing.B) {
	stage := NewStage(latencyReranker(0), &recordingObserver{}, nil, Options{Budget: 2 * time.Second})
	hits := candidates(50)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = stage.Apply(ctx, "proj-bench", "q", hits)
	}
}
