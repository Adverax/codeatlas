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
	for _, k := range []string{"ingestion:jobs:pending", "ingestion:jobs:known"} {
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

// TestIntegration_Queue_RecoverStrandedJob verifies a crashed worker's job is
// re-queued once its claim visibility lapses.
func TestIntegration_Queue_RecoverStrandedJob(t *testing.T) {
	rdb, ctx := connect(t)
	q := queue.New(rdb, queue.Options{Visibility: 300 * time.Millisecond, PollBlock: time.Second})

	if err := q.Enqueue(ctx, "job-B"); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	c, err := q.Claim(ctx, "crashed-worker")
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	_ = c
	// Simulate a crash: never Ack/Heartbeat. Wait for the claim to expire.
	time.Sleep(500 * time.Millisecond)

	n, err := q.Recover(ctx, "crashed-worker")
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if n != 1 {
		t.Fatalf("recovered = %d, want 1", n)
	}
	// The job is claimable again by a healthy worker.
	c2, err := q.Claim(ctx, "healthy-worker")
	if err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	if c2.JobID != "job-B" {
		t.Fatalf("re-claimed %q, want job-B", c2.JobID)
	}
	_ = q.Ack(ctx, c2)
}
