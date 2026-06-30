package generation

import (
	"context"
	"sort"
	"testing"
	"time"
)

// BenchAnswer_p95LatencyWithin10s documents the NFR-002 baseline (AC-078): the
// generation step's p95 over 50 representative answers must stay within the 10s
// budget. With the in-process fake provider this measures the assembly/parse/
// citation-enforcement overhead the generator adds on the hot path (the network
// LLM latency is exercised separately by the REST adapter tests). It runs as a
// normal test so `go test ./...` enforces the budget without `-bench`.
func BenchAnswer_p95LatencyWithin10s(t *testing.T) {
	p := &fakeProvider{content: `{
		"facts": [{"statement": "x", "citations": [1]}],
		"reasoning": ["r"],
		"assumptions": ["a"]
	}`}
	g := newGen(t, p, nil)
	in := inputWith(
		chunk("c1", "internal/auth/token.go", "func ValidateToken() {}", 10, 30, "ValidateToken"),
		chunk("c2", "internal/auth/key.go", "func verify() {}", 5, 15, "verify"),
	)

	n := 50
	lat := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		start := time.Now()
		if _, err := g.Generate(context.Background(), in); err != nil {
			t.Fatalf("Generate: %v", err)
		}
		lat = append(lat, time.Since(start))
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	idx := int(float64(n)*0.95) - 1
	p95 := lat[idx]
	if p95 > 10*time.Second {
		t.Fatalf("p95 generation latency %s exceeds the 10s budget (NFR-002)", p95)
	}
	t.Logf("p95 generation overhead: %s", p95)
}

// TestBenchHarnessRuns wires the benchmark into the default test run.
func TestBenchHarnessRuns(t *testing.T) { BenchAnswer_p95LatencyWithin10s(t) }
