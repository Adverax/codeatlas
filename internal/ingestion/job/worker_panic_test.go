package job_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/clone"
	"github.com/adverax/codeatlas/internal/ingestion/job"
)

// panicCloner panics on every Clone call, simulating a job-level panic in the
// orchestration steps (before any per-file work), which propagates through
// orchestrator.Run and into Worker.process.
type panicCloner struct{ msg string }

func (p *panicCloner) Clone(_ context.Context, _ clone.Spec) (clone.Workspace, error) {
	panic(p.msg)
}

// trackingMetrics records the number of JobStarted / JobFinished calls so tests
// can verify gauge balance after a panic.
type trackingMetrics struct {
	mu       sync.Mutex
	started  int
	finished int
}

func (m *trackingMetrics) JobStarted() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.started++
}

func (m *trackingMetrics) JobFinished(bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finished++
}

func (m *trackingMetrics) counts() (started, finished int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.started, m.finished
}

// TestWorker_JobLevelPanicRecovered (safety gate): a panic inside the job
// orchestration steps (clone/detect/complete) propagates through
// orchestrator.Run and into Worker.process, which must catch it so the worker
// process and all sibling workers keep running. Specifically:
//   - the claim is nacked so the job can be re-queued by the janitor (ADR-0015)
//   - the worker loop continues — Run does NOT return/exit after the panic
//   - the active_workers / inflight_jobs gauges are balanced (JobFinished called
//     exactly once for each JobStarted call, preventing gauge drift)
func TestWorker_JobLevelPanicRecovered(t *testing.T) {
	mem := newMemStore()
	seedJob(mem, "job-1", "p1", "trig-1")

	// A cloner that panics simulates a job-level panic before per-file work.
	cloner := &panicCloner{msg: "simulated clone panic"}
	orch := newOrchestrator(mem, cloner, job.NopIndexer{})

	metrics := &trackingMetrics{}

	// deadlineQueue yields exactly one claim ("job-1"), then blocks until ctx
	// is cancelled — so after the panic recovery the worker loop stays alive
	// waiting for the next claim.
	q := newDeadlineQueue()
	w := job.NewWorker("w1", q, orch, time.Hour, nil)
	w.SetMetrics(metrics)

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() { _ = w.Run(ctx); close(runDone) }()

	// Wait for the nack: this proves the panic was recovered and the claim was
	// released (re-queueable) rather than silently dropped.
	select {
	case <-q.nacked:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("Nack was never invoked — worker may have crashed or not recovered the panic")
	}

	// Verify gauge balance: JobFinished must have been called once for the one
	// JobStarted call (no gauge leak).
	started, finished := metrics.counts()
	if started != 1 {
		t.Errorf("JobStarted called %d times, want 1", started)
	}
	if finished != 1 {
		t.Errorf("JobFinished called %d times after panic, want 1 (active_workers/inflight_jobs gauge leak)", finished)
	}

	// The worker loop must still be alive — Run is blocking waiting for the next
	// claim, it must NOT have exited after the panic.
	select {
	case <-runDone:
		t.Error("Worker.Run exited after job-level panic — the worker loop should continue")
	default: // correct: still running
	}

	// Clean shutdown.
	cancel()
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Worker.Run did not exit after context cancellation")
	}
}
