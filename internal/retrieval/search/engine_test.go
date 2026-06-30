package search

import (
	"context"
	"math"
	"math/rand"
	"sort"
	"testing"
	"time"
)

// fakeEmbedder returns a deterministic small-dimension vector for a text so tests
// run without EXT-003 and without the 1536-wide hash embedder.
type fakeEmbedder struct {
	dim int
	vec []float32 // when set, returned for every query (tests that pin the vector)
}

func (f fakeEmbedder) EmbedQuery(_ context.Context, text string) ([]float32, error) {
	if f.vec != nil {
		return f.vec, nil
	}
	v := make([]float32, f.dim)
	seed := rand.New(rand.NewSource(int64(len(text))))
	for i := range v {
		v[i] = float32(seed.NormFloat64())
	}
	return v, nil
}

// fakeStore is an in-memory brute-force nearest-neighbour store used to exercise
// the engine and to measure retrieval latency without infrastructure.
type fakeStore struct {
	vectors []ChunkHit
	raw     [][]float32
	delay   time.Duration
}

func (s *fakeStore) SearchByVector(ctx context.Context, q VectorQuery) ([]ChunkHit, error) {
	if s.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.delay):
		}
	}
	type scored struct {
		hit   ChunkHit
		score float64
	}
	out := make([]scored, 0, len(s.raw))
	for i, v := range s.raw {
		out = append(out, scored{hit: s.vectors[i], score: cosine(q.Vector, v)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].score > out[j].score })
	if q.TopK < len(out) {
		out = out[:q.TopK]
	}
	res := make([]ChunkHit, len(out))
	for i, o := range out {
		h := o.hit
		h.Score = o.score
		res[i] = h
	}
	return res, nil
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// TestEngine_RetrieveReturnsRankedHits verifies the engine embeds the query and
// returns the store's ranked hits, applying the configured TopK.
func TestEngine_RetrieveReturnsRankedHits(t *testing.T) {
	dim := 16
	store := &fakeStore{}
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 50; i++ {
		v := make([]float32, dim)
		for j := range v {
			v[j] = float32(rng.NormFloat64())
		}
		store.raw = append(store.raw, v)
		store.vectors = append(store.vectors, ChunkHit{ChunkID: string(rune('a' + i%26)), FilePath: "f.go", SnapshotID: "s1"})
	}

	eng, err := NewEngine(fakeEmbedder{dim: dim}, store, Options{TopK: 5, Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	hits, err := eng.Retrieve(context.Background(), Request{ProjectID: "p", QueryText: "anything"})
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	if len(hits) != 5 {
		t.Fatalf("got %d hits; want TopK=5", len(hits))
	}
	for i := 1; i < len(hits); i++ {
		if hits[i-1].Score < hits[i].Score {
			t.Errorf("hits not ranked descending at %d: %f < %f", i, hits[i-1].Score, hits[i].Score)
		}
	}
}

// TestEngine_RespectsTimeout verifies the NFR-003 budget: a slow store is aborted
// by the engine timeout.
func TestEngine_RespectsTimeout(t *testing.T) {
	store := &fakeStore{delay: 200 * time.Millisecond}
	eng, _ := NewEngine(fakeEmbedder{dim: 8}, store, Options{TopK: 3, Timeout: 20 * time.Millisecond})
	_, err := eng.Retrieve(context.Background(), Request{ProjectID: "p", QueryText: "q"})
	if err == nil {
		t.Fatal("expected a timeout error from the slow store")
	}
}

// TestEngine_RequiresProject verifies project scoping is mandatory.
func TestEngine_RequiresProject(t *testing.T) {
	eng, _ := NewEngine(fakeEmbedder{dim: 4}, &fakeStore{}, Options{})
	if _, err := eng.Retrieve(context.Background(), Request{QueryText: "q"}); err == nil {
		t.Error("expected error when project id is missing")
	}
}

// TestRetrieval_PipelineLatencyOverhead is a non-DB plumbing-latency proxy: it
// seeds a 100 000-vector IN-MEMORY brute-force store, runs a sample of
// representative queries through the full engine path (embed + ANN), and asserts
// the p95 latency is within the 1 s budget. This measures the engine's own
// goroutine and serialisation overhead, NOT the pgvector/HNSW path.
//
// The real NFR-003/AC-079 p95-over-HNSW gate is the integration test below
// (TestBenchRetrieval_p95LatencyWithin1s, build tag "integration"), which runs
// against a real pgvector instance and is the authoritative AC-079 assertion.
func TestRetrieval_PipelineLatencyOverhead(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping latency baseline in -short mode")
	}
	const (
		corpus = 100_000
		dim    = 96 // reduced width keeps the in-process corpus light; HNSW is the real path
		trials = 50
	)
	rng := rand.New(rand.NewSource(42))
	store := &fakeStore{}
	store.raw = make([][]float32, corpus)
	store.vectors = make([]ChunkHit, corpus)
	for i := 0; i < corpus; i++ {
		v := make([]float32, dim)
		for j := range v {
			v[j] = float32(rng.NormFloat64())
		}
		store.raw[i] = v
		store.vectors[i] = ChunkHit{ChunkID: "c", FilePath: "f.go", SnapshotID: "s1"}
	}

	eng, err := NewEngine(fakeEmbedder{dim: dim}, store, Options{TopK: 20, Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	lat := make([]time.Duration, trials)
	for i := 0; i < trials; i++ {
		start := time.Now()
		if _, err := eng.Retrieve(context.Background(), Request{ProjectID: "p", QueryText: "representative query"}); err != nil {
			t.Fatalf("trial %d: %v", i, err)
		}
		lat[i] = time.Since(start)
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	idx := (len(lat)*95 + 99) / 100 // ceil(0.95*N)
	if idx > len(lat) {
		idx = len(lat)
	}
	p95 := lat[idx-1]
	if p95 > time.Second {
		t.Fatalf("p95 retrieval latency %s exceeds the 1s budget (NFR-003)", p95)
	}
	t.Logf("p95 retrieval latency over %d-vector corpus: %s", corpus, p95)
}
