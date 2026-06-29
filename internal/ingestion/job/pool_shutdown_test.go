package job_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/job"
	"go.uber.org/goleak"
)

// TestWorkerPool_GracefulShutdownNoLeak (NFR-008 resilience): a running pool that
// is processing jobs shuts down cleanly when its context is cancelled — every
// worker loop returns, the per-claim heartbeat goroutines stop, and no goroutine
// is leaked (verified with goleak). In-flight jobs are drained via the existing
// bounded ack/nack ops.
func TestWorkerPool_GracefulShutdownNoLeak(t *testing.T) {
	defer goleak.VerifyNone(t)

	const n = 12

	store := newMemStore()
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		ids[i] = fmt.Sprintf("job-%d", i)
		seedJob(store, ids[i], fmt.Sprintf("proj-%d", i), fmt.Sprintf("trig-%d", i))
	}
	cloner := &fakeCloner{files: map[string]string{"main.go": "package main\nfunc main() {}\n"}}
	// A slow indexer keeps jobs in-flight while we trigger shutdown, so the drain
	// path is genuinely exercised.
	orch := job.NewOrchestrator(job.Deps{
		Store: store, Cloner: cloner, Credentials: staticCreds{},
		Exclusions: store, Connections: store, Indexer: &sleepIndexer{per: 20 * time.Millisecond},
		Snapshots: store, Observer: nopObserver{},
	})

	q := newPoolQueue(ids...)
	ctx, cancel := context.WithCancel(context.Background())

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		w := job.NewWorker(fmt.Sprintf("w-%d", i), q, orch, 5*time.Millisecond, nil)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = w.Run(ctx)
		}()
	}

	// Let the pool pick up work, then cancel and require a bounded drain.
	time.Sleep(30 * time.Millisecond)
	cancel()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("worker pool did not drain within 10s after cancellation (possible goroutine hang)")
	}
}
