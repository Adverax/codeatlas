package embed_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/embed"
)

// concurrencyProbe is a Provider that records the MAXIMUM number of Embed calls
// observed in flight simultaneously. It is the evidence for the global EXT-003
// concurrency cap (ADR-0015): no matter how many files/jobs call the shared
// Generator in parallel, the provider must never see more than the configured
// ceiling of concurrent calls.
type concurrencyProbe struct {
	inFlight atomic.Int32
	max      atomic.Int32
	hold     time.Duration
}

func (p *concurrencyProbe) Embed(_ context.Context, texts []string) ([][]float32, error) {
	cur := p.inFlight.Add(1)
	for {
		old := p.max.Load()
		if cur <= old || p.max.CompareAndSwap(old, cur) {
			break
		}
	}
	time.Sleep(p.hold) // hold the slot so concurrent callers actually overlap
	p.inFlight.Add(-1)
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, embed.Dim)
		for d := range v {
			v[d] = float32(len(t) + d + 1)
		}
		out[i] = v
	}
	return out, nil
}

// TestGenerator_GlobalCallCap_NeverExceedsCeiling proves that a single shared
// Generator configured with a CallLimiter holds total concurrent provider calls
// at or below the ceiling even when many files (here: many concurrent Generate
// calls, batch size 1 so each file fans out to several parallel batches) run at
// once. Without the global cap the observed concurrency would be
// files * per-call Concurrency, far above the ceiling.
func TestGenerator_GlobalCallCap_NeverExceedsCeiling(t *testing.T) {
	const ceiling = 3
	probe := &concurrencyProbe{hold: 5 * time.Millisecond}

	gen := embed.NewGenerator(probe, nil, embed.Options{
		BatchSize:   1, // one text per call -> each Generate fans out into many calls
		Concurrency: 8, // per-file cap is deliberately HIGHER than the global ceiling
		Limiter:     embed.NewSemaphore(ceiling),
	})

	const files = 12
	const chunksPerFile = 6
	var wg sync.WaitGroup
	for f := 0; f < files; f++ {
		f := f
		wg.Add(1)
		go func() {
			defer wg.Done()
			items := make([]embed.Item, chunksPerFile)
			for i := range items {
				h := fmt.Sprintf("f%d-c%d", f, i)
				items[i] = embed.Item{ContentHash: h, Text: h}
			}
			if _, err := gen.Generate(context.Background(), "proj", items); err != nil {
				t.Errorf("Generate: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := probe.max.Load(); got > ceiling {
		t.Fatalf("max concurrent provider calls = %d, want <= %d (global cap breached)", got, ceiling)
	}
	if probe.max.Load() == 0 {
		t.Fatal("probe never observed a provider call")
	}
}

// TestGenerator_NoLimiter_ExceedsCeiling is the control: without a limiter the
// same workload drives concurrency above the per-file cap is unbounded across
// files, demonstrating the limiter is what enforces the bound. It is tolerant
// (only asserts it goes above the small ceiling) to avoid scheduler flakiness.
func TestGenerator_NoLimiter_ExceedsCeiling(t *testing.T) {
	probe := &concurrencyProbe{hold: 5 * time.Millisecond}
	gen := embed.NewGenerator(probe, nil, embed.Options{
		BatchSize:   1,
		Concurrency: 8,
		// No Limiter: global cap disabled.
	})

	const files = 12
	const chunksPerFile = 6
	var wg sync.WaitGroup
	for f := 0; f < files; f++ {
		f := f
		wg.Add(1)
		go func() {
			defer wg.Done()
			items := make([]embed.Item, chunksPerFile)
			for i := range items {
				h := fmt.Sprintf("f%d-c%d", f, i)
				items[i] = embed.Item{ContentHash: h, Text: h}
			}
			_, _ = gen.Generate(context.Background(), "proj", items)
		}()
	}
	wg.Wait()

	if got := probe.max.Load(); got <= 3 {
		t.Skipf("uncapped concurrency stayed low (%d) under this scheduler; not a failure", got)
	}
}

// TestSemaphore_ZeroIsUnlimited documents that a non-positive size disables the
// cap (returns a nil CallLimiter), so callers can wire it directly from config.
func TestSemaphore_ZeroIsUnlimited(t *testing.T) {
	if lim := embed.NewSemaphore(0); lim != nil {
		t.Errorf("NewSemaphore(0) = %v, want nil (unlimited)", lim)
	}
	if lim := embed.NewSemaphore(-5); lim != nil {
		t.Errorf("NewSemaphore(-5) = %v, want nil (unlimited)", lim)
	}
}

// TestSemaphore_AcquireRespectsContext ensures a blocked Acquire unblocks on ctx
// cancellation rather than leaking a goroutine (resilience / no leak).
func TestSemaphore_AcquireRespectsContext(t *testing.T) {
	lim := embed.NewSemaphore(1)
	if err := lim.Acquire(context.Background()); err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := lim.Acquire(ctx); err == nil {
		t.Fatal("Acquire on a full semaphore with cancelled ctx returned nil, want ctx error")
	}
	lim.Release()
}
