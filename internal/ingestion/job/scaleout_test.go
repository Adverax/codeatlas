package job_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ingevents "github.com/adverax/codeatlas/internal/ingestion/events"
	"github.com/adverax/codeatlas/internal/ingestion/job"
	"github.com/adverax/codeatlas/internal/ingestion/queue"
)

// barrierIndexer proves real concurrency: each Index call registers itself as
// in-flight, records the high-water mark, and blocks until `target` calls are
// simultaneously in flight (then all proceed). It thus deadlocks unless at least
// `target` files/jobs are genuinely processed in parallel. failPaths return an
// *IndexError so per-file failure isolation can be asserted.
type barrierIndexer struct {
	target    int
	mu        sync.Mutex
	inflight  int
	max       int
	gate      chan struct{}
	indexed   int32
	failPaths map[string]bool
}

func newBarrierIndexer(target int) *barrierIndexer {
	return &barrierIndexer{target: target, gate: make(chan struct{}), failPaths: map[string]bool{}}
}

func (b *barrierIndexer) Index(ctx context.Context, req job.IndexRequest) (job.IndexResult, error) {
	b.mu.Lock()
	b.inflight++
	if b.inflight > b.max {
		b.max = b.inflight
	}
	reached := b.inflight >= b.target
	b.mu.Unlock()
	if reached {
		select {
		case <-b.gate:
		default:
			close(b.gate) // release everyone once the barrier is met
		}
	}
	select {
	case <-b.gate:
	case <-ctx.Done():
		b.mu.Lock()
		b.inflight--
		b.mu.Unlock()
		return job.IndexResult{}, ctx.Err()
	}
	b.mu.Lock()
	b.inflight--
	b.mu.Unlock()

	if b.failPaths[req.Path] {
		return job.IndexResult{}, &job.IndexError{Parser: "text", Err: errors.New("boom: simulated index failure")}
	}
	atomic.AddInt32(&b.indexed, 1)
	return job.IndexResult{ChunkCount: 1, EmbeddingsCreated: 1, ContentHash: "h-" + req.Path}, nil
}

func (b *barrierIndexer) maxConcurrency() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.max
}

// goSource returns a trivially-parseable Go file body unique per file.
func goSource(i int) string {
	return fmt.Sprintf("package main\n\n// file %d\nfunc f%d() {}\n", i, i)
}

// TestIntraJob_FilesProcessedConcurrently (NFR-001): within ONE IngestionJob,
// files are chunk→embed→stored concurrently (not one-at-a-time), one file's
// failure is isolated, and the job still emits EXACTLY ONE job_started and EXACTLY
// ONE terminal event.
func TestIntraJob_FilesProcessedConcurrently(t *testing.T) {
	const files = 10
	const concurrency = 4

	store := newMemStore()
	src := map[string]string{}
	for i := 0; i < files; i++ {
		src[fmt.Sprintf("pkg/file%d.go", i)] = goSource(i)
	}
	cloner := &fakeCloner{files: src}
	idx := newBarrierIndexer(concurrency) // barrier deadlocks unless ≥concurrency overlap
	idx.failPaths["pkg/file3.go"] = true  // isolation: one file fails

	orch := job.NewOrchestrator(job.Deps{
		Store:           store,
		Cloner:          cloner,
		Credentials:     staticCreds{},
		Exclusions:      store,
		Connections:     store,
		Indexer:         idx,
		Snapshots:       store,
		Observer:        nopObserver{},
		FileConcurrency: concurrency,
	})

	id := seedJob(store, "job-1", "p1", "trig-1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := orch.Run(ctx, id); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := idx.maxConcurrency(); got < concurrency {
		t.Fatalf("max concurrent file processing = %d, want >= %d (intra-job parallelism not happening)", got, concurrency)
	}

	// Exactly one lifecycle start and one terminal event.
	if n := len(store.eventsOfType(ingevents.TypeIngestionJobStarted)); n != 1 {
		t.Errorf("job_started events = %d, want 1", n)
	}
	terminal := len(store.eventsOfType(ingevents.TypeIngestionJobCompleted)) +
		len(store.eventsOfType(ingevents.TypeIngestionJobPartiallyFailed))
	if terminal != 1 {
		t.Errorf("terminal job events = %d, want exactly 1", terminal)
	}
	// One file failed -> partially_failed (isolation: the other 9 indexed).
	if n := len(store.eventsOfType(ingevents.TypeIngestionJobPartiallyFailed)); n != 1 {
		t.Errorf("partially_failed events = %d, want 1 (failure not isolated?)", n)
	}
	if got := atomic.LoadInt32(&idx.indexed); got != files-1 {
		t.Errorf("indexed files = %d, want %d (the non-failing files)", got, files-1)
	}
}

// poolQueue is an in-memory competing-consumer ClaimQueue: each pending job id is
// handed to exactly one Claim caller (distinct claims), so any double-processing
// would show up as an id claimed/acked twice.
type poolQueue struct {
	mu      sync.Mutex
	pending []string
	claims  map[string]int
	acks    map[string]int
}

func newPoolQueue(ids ...string) *poolQueue {
	return &poolQueue{pending: append([]string(nil), ids...), claims: map[string]int{}, acks: map[string]int{}}
}

func (q *poolQueue) Claim(ctx context.Context, worker string) (queue.Claim, error) {
	q.mu.Lock()
	if len(q.pending) == 0 {
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return queue.Claim{}, ctx.Err()
		case <-time.After(2 * time.Millisecond):
			return queue.Claim{}, queue.ErrEmpty
		}
	}
	id := q.pending[0]
	q.pending = q.pending[1:]
	q.claims[id]++
	q.mu.Unlock()
	return queue.Claim{JobID: id, Worker: worker}, nil
}

func (q *poolQueue) Heartbeat(context.Context, queue.Claim) error { return nil }

func (q *poolQueue) Ack(_ context.Context, c queue.Claim) error {
	q.mu.Lock()
	q.acks[c.JobID]++
	q.mu.Unlock()
	return nil
}

func (q *poolQueue) Nack(_ context.Context, c queue.Claim) error {
	q.mu.Lock()
	q.pending = append(q.pending, c.JobID) // retryable: back to pending
	q.mu.Unlock()
	return nil
}

func (q *poolQueue) ackedDistinct() (total, distinct int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, n := range q.acks {
		total += n
		distinct++
	}
	return total, distinct
}

// TestWorkerPool_ClaimsDistinctJobsConcurrently (NFR-008, AC-084): a pool of N≥10
// workers drawing from one shared queue processes ≥10 distinct jobs CONCURRENTLY
// (proven by a barrier that requires all 10 in flight at once) with no
// double-processing — every job is acked exactly once.
func TestWorkerPool_ClaimsDistinctJobsConcurrently(t *testing.T) {
	const n = 10

	store := newMemStore()
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		ids[i] = fmt.Sprintf("job-%d", i)
		seedJob(store, ids[i], fmt.Sprintf("proj-%d", i), fmt.Sprintf("trig-%d", i))
	}
	// Each job has a single file; the barrier across all jobs forces 10-way
	// concurrency at the POOL level.
	cloner := &fakeCloner{files: map[string]string{"main.go": "package main\nfunc main() {}\n"}}
	idx := newBarrierIndexer(n)
	orch := job.NewOrchestrator(job.Deps{
		Store: store, Cloner: cloner, Credentials: staticCreds{},
		Exclusions: store, Connections: store, Indexer: idx,
		Snapshots: store, Observer: nopObserver{},
	})

	q := newPoolQueue(ids...)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		w := job.NewWorker(fmt.Sprintf("w-%d", i), q, orch, time.Hour, nil)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = w.Run(ctx)
		}()
	}

	// Wait until all 10 jobs are acked, then stop the pool.
	deadline := time.After(15 * time.Second)
	for {
		total, distinct := q.ackedDistinct()
		if distinct == n && total == n {
			break
		}
		select {
		case <-deadline:
			cancel()
			wg.Wait()
			t.Fatalf("only %d/%d jobs acked (total acks=%d); pool did not drain", distinct, n, total)
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	wg.Wait()

	if got := idx.maxConcurrency(); got < n {
		t.Fatalf("max concurrent jobs = %d, want >= %d (pool not running ≥10 concurrently)", got, n)
	}
	total, distinct := q.ackedDistinct()
	if distinct != n || total != n {
		t.Fatalf("acks: distinct=%d total=%d, want %d/%d (double-processing?)", distinct, total, n, n)
	}
	// Each project has exactly one terminal completed event (no cross contamination).
	if c := len(store.eventsOfType(ingevents.TypeIngestionJobCompleted)); c != n {
		t.Fatalf("completed events = %d, want %d", c, n)
	}
}

// sleepIndexer takes a fixed wall-clock duration per file (no barrier), used to
// compare serial vs parallel throughput.
type sleepIndexer struct {
	per     time.Duration
	indexed int32
}

func (s *sleepIndexer) Index(ctx context.Context, req job.IndexRequest) (job.IndexResult, error) {
	select {
	case <-time.After(s.per):
	case <-ctx.Done():
		return job.IndexResult{}, ctx.Err()
	}
	atomic.AddInt32(&s.indexed, 1)
	return job.IndexResult{ChunkCount: 1, EmbeddingsCreated: 1, ContentHash: "h-" + req.Path}, nil
}

func runWithConcurrency(t *testing.T, files, concurrency int, per time.Duration) time.Duration {
	t.Helper()
	store := newMemStore()
	src := map[string]string{}
	for i := 0; i < files; i++ {
		src[fmt.Sprintf("pkg/file%d.go", i)] = goSource(i)
	}
	orch := job.NewOrchestrator(job.Deps{
		Store: store, Cloner: &fakeCloner{files: src}, Credentials: staticCreds{},
		Exclusions: store, Connections: store, Indexer: &sleepIndexer{per: per},
		Snapshots: store, Observer: nopObserver{}, FileConcurrency: concurrency,
	})
	id := seedJob(store, "job-1", "p1", "trig-1")
	start := time.Now()
	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run(concurrency=%d): %v", concurrency, err)
	}
	return time.Since(start)
}

// TestIntraJob_ParallelMateriallyFasterThanSerial is NFR-001 evidence: the
// parallel file path is materially faster than processing files one at a time
// (we do NOT index a real 100k-LOC repo; this is the simulated-throughput proof).
func TestIntraJob_ParallelMateriallyFasterThanSerial(t *testing.T) {
	if testing.Short() {
		t.Skip("throughput comparison skipped in -short")
	}
	const files = 16
	const per = 15 * time.Millisecond

	serial := runWithConcurrency(t, files, 1, per)
	parallel := runWithConcurrency(t, files, 8, per)

	t.Logf("serial=%s parallel=%s speedup=%.1fx", serial, parallel, float64(serial)/float64(parallel))
	// 8-way parallelism over 16 files should comfortably beat half the serial time.
	if parallel >= serial/2 {
		t.Fatalf("parallel (%s) not materially faster than serial (%s)", parallel, serial)
	}
}

// BenchmarkIntraJob_ParallelFiles is a Go benchmark of the parallel file path as
// additional NFR-001 evidence.
func BenchmarkIntraJob_ParallelFiles(b *testing.B) {
	const files = 32
	src := map[string]string{}
	for i := 0; i < files; i++ {
		src[fmt.Sprintf("pkg/file%d.go", i)] = goSource(i)
	}
	cloner := &fakeCloner{files: src}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		store := newMemStore()
		orch := job.NewOrchestrator(job.Deps{
			Store: store, Cloner: cloner, Credentials: staticCreds{},
			Exclusions: store, Connections: store, Indexer: &sleepIndexer{per: time.Millisecond},
			Snapshots: store, Observer: nopObserver{}, FileConcurrency: 8,
		})
		id := seedJob(store, fmt.Sprintf("job-%d", n), "p1", fmt.Sprintf("trig-%d", n))
		if err := orch.Run(context.Background(), id); err != nil {
			b.Fatalf("Run: %v", err)
		}
	}
}
