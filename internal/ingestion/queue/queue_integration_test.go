//go:build integration

package queue_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/adverax/codeatlas/internal/ingestion/queue"
)

// connect returns a Redis client and a cleanup that flushes the test keyspace.
func connect(t *testing.T) (*redis.Client, context.Context) {
	t.Helper()
	url := os.Getenv("CODEATLAS_REDIS_URL")
	if url == "" {
		t.Skip("CODEATLAS_REDIS_URL not set; skipping queue integration test")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatalf("parse redis url: %v", err)
	}
	rdb := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("redis unreachable: %v", err)
	}
	// Isolate by clearing only this suite's keys.
	for _, k := range []string{
		"ingestion:jobs:pending", "ingestion:jobs:known",
		"ingestion:jobs:processing", "ingestion:jobs:owners",
	} {
		rdb.Del(ctx, k)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb, ctx
}

// TestIntegration_Queue_IdempotentEnqueueAndClaim verifies competing-consumer
// semantics: a job is enqueued once even on duplicate Enqueue, and exactly one
// claim succeeds.
func TestIntegration_Queue_IdempotentEnqueueAndClaim(t *testing.T) {
	rdb, ctx := connect(t)
	q := queue.New(rdb, queue.Options{Visibility: 5 * time.Second, PollBlock: time.Second})

	for i := 0; i < 3; i++ {
		if err := q.Enqueue(ctx, "job-A"); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}
	depth, err := q.Depth(ctx)
	if err != nil {
		t.Fatalf("depth: %v", err)
	}
	if depth != 1 {
		t.Fatalf("queue depth = %d, want 1 (idempotent enqueue)", depth)
	}

	c1, err := q.Claim(ctx, "worker-1")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if c1.JobID != "job-A" {
		t.Fatalf("claimed %q, want job-A", c1.JobID)
	}

	// A second claim finds nothing (the job is held by worker-1).
	if _, err := q.Claim(ctx, "worker-2"); err != queue.ErrEmpty {
		t.Fatalf("second claim err = %v, want ErrEmpty", err)
	}

	if err := q.Ack(ctx, c1); err != nil {
		t.Fatalf("ack: %v", err)
	}
}

// TestIntegration_Queue_JanitorReclaimsHardCrashedWorker proves the
// visibility-timeout recovery is INDEPENDENT of the ephemeral worker id (ADR-0015,
// NFR-008): a worker claims a job and "hard-crashes" (never Acks/Heartbeats and
// never comes back under the same id); the global janitor sweep — not the crashed
// worker — reclaims it once its deadline lapses, and a DIFFERENT worker can then
// re-claim it.
func TestIntegration_Queue_JanitorReclaimsHardCrashedWorker(t *testing.T) {
	rdb, ctx := connect(t)
	q := queue.New(rdb, queue.Options{Visibility: 300 * time.Millisecond, PollBlock: time.Second})

	if err := q.Enqueue(ctx, "job-B"); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	c, err := q.Claim(ctx, "crashed-worker-pid-1@hostA")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if c.JobID != "job-B" {
		t.Fatalf("claimed %q, want job-B", c.JobID)
	}

	// Before the deadline, the janitor must NOT steal a live claim.
	if n, err := q.ReclaimExpired(ctx, time.Now()); err != nil || n != 0 {
		t.Fatalf("premature reclaim n=%d err=%v, want 0/nil", n, err)
	}
	// A second worker cannot claim it while it is held.
	if _, err := q.Claim(ctx, "worker-2"); err != queue.ErrEmpty {
		t.Fatalf("claim while held err=%v, want ErrEmpty", err)
	}

	// Simulate a hard crash: never Ack/Heartbeat. Wait for the deadline to lapse.
	time.Sleep(500 * time.Millisecond)

	// The janitor (run by anyone, not the crashed worker) reclaims it.
	n, err := q.ReclaimExpired(ctx, time.Now())
	if err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if n != 1 {
		t.Fatalf("reclaimed = %d, want 1", n)
	}

	// The job is now re-claimable by a brand-new, differently-identified worker.
	c2, err := q.Claim(ctx, "fresh-worker-pid-99@hostB")
	if err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	if c2.JobID != "job-B" {
		t.Fatalf("re-claimed %q, want job-B", c2.JobID)
	}
	if err := q.Ack(ctx, c2); err != nil {
		t.Fatalf("ack: %v", err)
	}
	// After the ack the job is fully drained (no processing entry lingers).
	if n, err := q.ReclaimExpired(ctx, time.Now().Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("post-ack reclaim n=%d err=%v, want 0/nil", n, err)
	}
}

// TestIntegration_Queue_HeartbeatPreventsReclaim verifies a worker that keeps
// heartbeating retains its claim across what would otherwise be the visibility
// deadline, so the janitor does not steal an in-progress job.
func TestIntegration_Queue_HeartbeatPreventsReclaim(t *testing.T) {
	rdb, ctx := connect(t)
	q := queue.New(rdb, queue.Options{Visibility: 300 * time.Millisecond, PollBlock: time.Second})

	if err := q.Enqueue(ctx, "job-C"); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	c, err := q.Claim(ctx, "live-worker")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := q.Heartbeat(ctx, c); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	// Original deadline has now passed, but the heartbeat extended it.
	time.Sleep(150 * time.Millisecond)
	if n, err := q.ReclaimExpired(ctx, time.Now()); err != nil || n != 0 {
		t.Fatalf("reclaim after heartbeat n=%d err=%v, want 0/nil (claim still live)", n, err)
	}
	_ = q.Ack(ctx, c)
}
