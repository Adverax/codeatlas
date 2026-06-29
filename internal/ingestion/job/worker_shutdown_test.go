package job_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/job"
	"github.com/adverax/codeatlas/internal/ingestion/queue"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// deadlineQueue is a fake ClaimQueue that records whether the post-processing
// Ack/Nack ran under a DEADLINE-BOUNDED context. The first Claim yields one job;
// subsequent Claims block until ctx is cancelled (so Worker.Run exits on
// shutdown).
type deadlineQueue struct {
	claimed     bool
	acked       chan struct{}
	nacked      chan struct{}
	ackBounded  bool
	ackErrNil   bool
	nackBounded bool
}

func newDeadlineQueue() *deadlineQueue {
	return &deadlineQueue{acked: make(chan struct{}), nacked: make(chan struct{})}
}

func (q *deadlineQueue) Claim(ctx context.Context, worker string) (queue.Claim, error) {
	if q.claimed {
		<-ctx.Done()
		return queue.Claim{}, ctx.Err()
	}
	q.claimed = true
	return queue.Claim{JobID: "job-1", Worker: worker}, nil
}

func (q *deadlineQueue) Heartbeat(context.Context, queue.Claim) error { return nil }

func (q *deadlineQueue) Ack(ctx context.Context, _ queue.Claim) error {
	_, q.ackBounded = ctx.Deadline()
	q.ackErrNil = ctx.Err() == nil
	close(q.acked)
	return nil
}

func (q *deadlineQueue) Nack(ctx context.Context, _ queue.Claim) error {
	_, q.nackBounded = ctx.Deadline()
	close(q.nacked)
	return nil
}

// errStartStore forces Worker.process down the Nack path by failing the start
// transition with a retryable (non-LostClaim) error.
type errStartStore struct{ *memStore }

func (errStartStore) StartJob(context.Context, *job.IngestionJob, platformevents.Event) (bool, error) {
	return false, errors.New("boom: store unavailable")
}

// TestWorker_ShutdownAckIsDeadlineBounded (F-003): after a job completes the
// worker Acks under a context that — although decoupled from cancellation
// (WithoutCancel) so the drain still runs — now carries a 5s DEADLINE, so an
// unresponsive Redis at shutdown can no longer block wg.Wait() forever.
func TestWorker_ShutdownAckIsDeadlineBounded(t *testing.T) {
	mem := newMemStore()
	seedJob(mem, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{"main.go": "package main\n"}}
	orch := newOrchestrator(mem, cloner, job.NopIndexer{})
	q := newDeadlineQueue()
	w := job.NewWorker("w1", q, orch, time.Hour, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = w.Run(ctx); close(done) }()

	select {
	case <-q.acked:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("Ack was never invoked")
	}
	cancel()
	<-done

	if !q.ackBounded {
		t.Error("Ack ran without a deadline — shutdown drain could hang on an unresponsive Redis")
	}
	if !q.ackErrNil {
		t.Error("Ack context already expired/cancelled — the post-cancel drain op would be skipped")
	}
}

// TestWorker_ShutdownNackIsDeadlineBounded (F-003): the retryable-failure Nack
// path is likewise deadline-bounded.
func TestWorker_ShutdownNackIsDeadlineBounded(t *testing.T) {
	mem := newMemStore()
	seedJob(mem, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{"main.go": "package main\n"}}
	orch := newOrchestratorWithStore(errStartStore{mem}, mem, cloner, job.NopIndexer{})
	q := newDeadlineQueue()
	w := job.NewWorker("w1", q, orch, time.Hour, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = w.Run(ctx); close(done) }()

	select {
	case <-q.nacked:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("Nack was never invoked")
	}
	cancel()
	<-done

	if !q.nackBounded {
		t.Error("Nack ran without a deadline — shutdown drain could hang on an unresponsive Redis")
	}
}
