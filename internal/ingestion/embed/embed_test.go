package embed_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/embed"
)

// fakeProvider records call/text counts and can be scripted to fail.
type fakeProvider struct {
	mu        sync.Mutex
	calls     int32
	textCount int32
	failTimes int   // fail the first failTimes calls
	failErr   error // error to return while failing
	dim       int
	maxBatch  int
}

func (f *fakeProvider) Embed(_ context.Context, texts []string) ([][]float32, error) {
	atomic.AddInt32(&f.calls, 1)
	atomic.AddInt32(&f.textCount, int32(len(texts)))
	f.mu.Lock()
	if f.maxBatch < len(texts) {
		f.maxBatch = len(texts)
	}
	fail := f.failTimes > 0
	if fail {
		f.failTimes--
	}
	f.mu.Unlock()
	if fail {
		return nil, f.failErr
	}
	dim := f.dim
	if dim == 0 {
		dim = embed.Dim // default to the schema-bound dimension so Generator's dim check passes
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, dim)
		for d := range v {
			v[d] = float32(len(t) + d + 1)
		}
		out[i] = v
	}
	return out, nil
}

// stubLookup serves reuse hits from an in-memory map keyed by content_hash.
type stubLookup struct {
	mu    sync.Mutex
	store map[string][]float32
	calls int32
}

func (s *stubLookup) FindEmbedding(_ context.Context, _ string, hash string) ([]float32, bool, error) {
	atomic.AddInt32(&s.calls, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.store[hash]
	return v, ok, nil
}

func items(hashes ...string) []embed.Item {
	out := make([]embed.Item, len(hashes))
	for i, h := range hashes {
		out[i] = embed.Item{ContentHash: h, Text: "text-" + h}
	}
	return out
}

func TestGenerator_NoLookup_EmbedsAll(t *testing.T) {
	t.Parallel()
	fp := &fakeProvider{}
	g := embed.NewGenerator(fp, nil, embed.Options{})
	res, err := g.Generate(context.Background(), "p", items("a", "b", "c"))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.Created != 3 || res.ReusedN != 0 {
		t.Fatalf("created=%d reused=%d, want 3/0", res.Created, res.ReusedN)
	}
	for i, v := range res.Vectors {
		if len(v) == 0 {
			t.Fatalf("vector %d empty", i)
		}
	}
}

// TestGenerator_ReuseSkipsProvider proves NFR-006: every chunk hash already in the
// store is reused with zero EXT-003 calls.
func TestGenerator_ReuseSkipsProvider(t *testing.T) {
	t.Parallel()
	lk := &stubLookup{store: map[string][]float32{
		"a": {1, 2, 3}, "b": {4, 5, 6}, "c": {7, 8, 9},
	}}
	fp := &fakeProvider{}
	g := embed.NewGenerator(fp, lk, embed.Options{})
	res, err := g.Generate(context.Background(), "p", items("a", "b", "c"))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.ReusedN != 3 || res.Created != 0 {
		t.Fatalf("reused=%d created=%d, want 3/0", res.ReusedN, res.Created)
	}
	if got := atomic.LoadInt32(&fp.calls); got != 0 {
		t.Fatalf("provider called %d times, want 0 (all reused)", got)
	}
	for i := range res.Reused {
		if !res.Reused[i] {
			t.Fatalf("item %d not marked reused", i)
		}
	}
}

func TestGenerator_PartialReuse(t *testing.T) {
	t.Parallel()
	lk := &stubLookup{store: map[string][]float32{"a": {1, 2, 3}}}
	fp := &fakeProvider{}
	g := embed.NewGenerator(fp, lk, embed.Options{})
	res, err := g.Generate(context.Background(), "p", items("a", "b", "c"))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.ReusedN != 1 || res.Created != 2 {
		t.Fatalf("reused=%d created=%d, want 1/2", res.ReusedN, res.Created)
	}
	if got := atomic.LoadInt32(&fp.textCount); got != 2 {
		t.Fatalf("embedded %d texts, want 2 (only the misses)", got)
	}
}

func TestGenerator_DeduplicatesRepeatedHashWithinCall(t *testing.T) {
	t.Parallel()
	fp := &fakeProvider{}
	g := embed.NewGenerator(fp, nil, embed.Options{})
	res, err := g.Generate(context.Background(), "p", items("a", "a", "a", "b"))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	// Only 2 distinct hashes embedded; the repeats reuse the resolved vector.
	if got := atomic.LoadInt32(&fp.textCount); got != 2 {
		t.Fatalf("embedded %d texts, want 2 distinct", got)
	}
	if res.Created != 2 {
		t.Fatalf("created=%d, want 2", res.Created)
	}
	// All four positions are filled and the repeats share one vector.
	if fmt.Sprint(res.Vectors[0]) != fmt.Sprint(res.Vectors[1]) {
		t.Fatal("repeated hash should resolve to the same vector")
	}
}

func TestGenerator_RetriesThenSucceeds(t *testing.T) {
	t.Parallel()
	fp := &fakeProvider{failTimes: 2, failErr: errors.New("503 transient")}
	g := embed.NewGenerator(fp, nil, embed.Options{MaxRetries: 3, BaseBackoff: time.Millisecond})
	_, err := g.Generate(context.Background(), "p", items("a"))
	if err != nil {
		t.Fatalf("Generate after retries: %v", err)
	}
	if got := atomic.LoadInt32(&fp.calls); got != 3 {
		t.Fatalf("provider calls = %d, want 3 (2 fail + 1 success)", got)
	}
}

func TestGenerator_NonRetryableStops(t *testing.T) {
	t.Parallel()
	fp := &fakeProvider{failTimes: 5, failErr: &embed.NonRetryableError{Err: errors.New("400 bad request")}}
	g := embed.NewGenerator(fp, nil, embed.Options{MaxRetries: 3, BaseBackoff: time.Millisecond})
	_, err := g.Generate(context.Background(), "p", items("a"))
	if err == nil {
		t.Fatal("expected a non-retryable error")
	}
	if got := atomic.LoadInt32(&fp.calls); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (no retry on non-retryable)", got)
	}
}

func TestGenerator_RetriesExhausted(t *testing.T) {
	t.Parallel()
	fp := &fakeProvider{failTimes: 99, failErr: errors.New("503 transient")}
	g := embed.NewGenerator(fp, nil, embed.Options{MaxRetries: 2, BaseBackoff: time.Millisecond})
	_, err := g.Generate(context.Background(), "p", items("a"))
	if err == nil {
		t.Fatal("expected exhausted-retries error")
	}
	if got := atomic.LoadInt32(&fp.calls); got != 3 {
		t.Fatalf("provider calls = %d, want 3 (1 + 2 retries)", got)
	}
}

func TestGenerator_BatchesRespectBatchSize(t *testing.T) {
	t.Parallel()
	fp := &fakeProvider{}
	g := embed.NewGenerator(fp, nil, embed.Options{BatchSize: 2, Concurrency: 2})
	hashes := make([]string, 5)
	for i := range hashes {
		hashes[i] = fmt.Sprintf("h%d", i)
	}
	_, err := g.Generate(context.Background(), "p", items(hashes...))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if fp.maxBatch > 2 {
		t.Fatalf("a batch had %d texts, exceeds BatchSize=2", fp.maxBatch)
	}
	if got := atomic.LoadInt32(&fp.calls); got != 3 {
		t.Fatalf("provider calls = %d, want 3 (ceil(5/2))", got)
	}
}

func TestGenerator_ContextCancelled(t *testing.T) {
	t.Parallel()
	fp := &fakeProvider{failTimes: 99, failErr: errors.New("503")}
	g := embed.NewGenerator(fp, nil, embed.Options{MaxRetries: 5, BaseBackoff: 50 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Generate(ctx, "p", items("a")); err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

// TestGenerator_WrongDimension_NonRetryableError verifies that a provider returning
// a vector whose length != embed.Dim produces a *embed.NonRetryableError with a
// clear dimension-mismatch message. Retrying a wrong-dimension response would never
// fix the issue (it is a configuration error), so the error must be non-retryable
// and the provider must be called exactly once.
func TestGenerator_WrongDimension_NonRetryableError(t *testing.T) {
	t.Parallel()
	// dim=3 simulates a model returning a 3-dim vector instead of the schema-bound Dim.
	fp := &fakeProvider{dim: 3}
	g := embed.NewGenerator(fp, nil, embed.Options{MaxRetries: 3, BaseBackoff: time.Millisecond})
	_, err := g.Generate(context.Background(), "p", items("a"))
	if err == nil {
		t.Fatal("expected a dimension-mismatch error, got nil")
	}
	var nr *embed.NonRetryableError
	if !errors.As(err, &nr) {
		t.Fatalf("err = %v (%T), want *embed.NonRetryableError (wrong dim must be non-retryable)", err, err)
	}
	// Must not retry: calling again would return the same wrong dimension.
	if got := atomic.LoadInt32(&fp.calls); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (wrong dim must not be retried)", got)
	}
	// Error message must identify both the returned and required dimensions.
	msg := err.Error()
	if !strings.Contains(msg, "dim=3") {
		t.Fatalf("error %q should mention the returned dimension (dim=3)", msg)
	}
	if !strings.Contains(msg, fmt.Sprintf("%d", embed.Dim)) {
		t.Fatalf("error %q should mention the required dimension (%d)", msg, embed.Dim)
	}
}

func TestHashEmbedder_DeterministicAndUnitNorm(t *testing.T) {
	t.Parallel()
	h := embed.NewHashEmbedder()
	a, err := h.Embed(context.Background(), []string{"hello", "hello", "world"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(a[0]) != embed.Dim {
		t.Fatalf("dim = %d, want %d", len(a[0]), embed.Dim)
	}
	if fmt.Sprint(a[0]) != fmt.Sprint(a[1]) {
		t.Fatal("HashEmbedder must be deterministic for equal text")
	}
	if fmt.Sprint(a[0]) == fmt.Sprint(a[2]) {
		t.Fatal("different text should produce different vectors")
	}
	var sumSq float64
	for _, v := range a[0] {
		sumSq += float64(v) * float64(v)
	}
	if sumSq < 0.99 || sumSq > 1.01 {
		t.Fatalf("vector norm^2 = %f, want ~1", sumSq)
	}
}
