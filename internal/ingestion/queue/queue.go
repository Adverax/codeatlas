// Package queue implements the Job Queue Adapter (COMP-008, ADR-0015) of CTX-002.
//
// IngestionJob ids land on a durable Redis list and N stateless worker replicas
// compete to claim them (the competing-consumers pattern). A claim is atomic and
// idempotent:
//
//   - BRPOPLPUSH atomically moves a job id from the pending list to a per-worker
//     processing list, so exactly one worker takes each id even under contention.
//   - A claim key (SET NX PX) acts as the visibility timeout: while held, the job
//     is invisible to the recovery sweep. A crashed worker's claim key expires,
//     and Recover re-queues any job still on a processing list whose claim has
//     lapsed — so no job is lost, and a redelivered job is deduplicated downstream
//     by the IngestionJob trigger_event_id uniqueness and chunk content_hash.
//
// Because one worker owns a claimed job for its whole lifetime, that job's ordered
// series of outbox events is produced by a single writer — this is the
// single-worker-per-job guarantee that satisfies per-aggregate event ordering
// (see Worktree notes).
package queue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Key namespaces. All queue state lives under the ingestion:jobs: prefix.
const (
	pendingKey    = "ingestion:jobs:pending"
	knownSetKey   = "ingestion:jobs:known"
	processingFmt = "ingestion:jobs:processing:%s"
	claimFmt      = "ingestion:jobs:claim:%s"
)

// ErrEmpty is returned by Claim when no job became available within the poll
// window (a normal idle condition, not an error to log loudly).
var ErrEmpty = errors.New("queue: no job available")

// Claim is a job a worker has taken ownership of. The worker must Heartbeat to
// retain the claim and Ack (success) or Nack (retryable failure) when done.
type Claim struct {
	JobID  string
	Worker string
}

// RedisQueue is the Redis-backed competing-consumer queue.
type RedisQueue struct {
	rdb        redis.Cmdable
	visibility time.Duration
	pollBlock  time.Duration
}

// Options tune the queue.
type Options struct {
	// Visibility is how long a claim is held before it is eligible for recovery.
	// Workers must Heartbeat within this window. Must be > 0.
	Visibility time.Duration
	// PollBlock bounds a single blocking Claim. Must be > 0 (and short enough that
	// the worker checks ctx between polls for graceful shutdown).
	PollBlock time.Duration
}

func (o Options) withDefaults() Options {
	if o.Visibility <= 0 {
		o.Visibility = 5 * time.Minute
	}
	if o.PollBlock <= 0 {
		o.PollBlock = 2 * time.Second
	}
	return o
}

// New builds a RedisQueue over an existing client.
func New(rdb redis.Cmdable, opts Options) *RedisQueue {
	opts = opts.withDefaults()
	return &RedisQueue{rdb: rdb, visibility: opts.Visibility, pollBlock: opts.PollBlock}
}

// Enqueue adds a job id to the pending list. It is idempotent: a job id already
// known to the queue (pending or in-flight) is not enqueued twice, so a
// redelivered trigger does not create duplicate queue entries.
func (q *RedisQueue) Enqueue(ctx context.Context, jobID string) error {
	added, err := q.rdb.SAdd(ctx, knownSetKey, jobID).Result()
	if err != nil {
		return fmt.Errorf("queue: mark known: %w", err)
	}
	if added == 0 {
		return nil // already enqueued / in-flight: idempotent no-op
	}
	if err := q.rdb.LPush(ctx, pendingKey, jobID).Err(); err != nil {
		// Roll back the known marker so a later retry can re-enqueue.
		_ = q.rdb.SRem(ctx, knownSetKey, jobID).Err()
		return fmt.Errorf("queue: push pending: %w", err)
	}
	return nil
}

// Claim blocks up to the poll window for a pending job, atomically moving it to
// the worker's processing list and taking a claim key. It returns ErrEmpty when
// nothing was available so the caller can loop and re-check ctx (graceful
// shutdown). worker identifies the claiming replica.
func (q *RedisQueue) Claim(ctx context.Context, worker string) (Claim, error) {
	jobID, err := q.rdb.BRPopLPush(ctx, pendingKey, q.processing(worker), q.pollBlock).Result()
	if errors.Is(err, redis.Nil) {
		return Claim{}, ErrEmpty
	}
	if err != nil {
		return Claim{}, fmt.Errorf("queue: claim: %w", err)
	}

	ok, err := q.rdb.SetNX(ctx, q.claim(jobID), worker, q.visibility).Result()
	if err != nil {
		return Claim{}, fmt.Errorf("queue: set claim key: %w", err)
	}
	if !ok {
		// A live claim already exists (a recovery race). Drop our processing-list
		// copy and report empty; the owner will finish it.
		_ = q.rdb.LRem(ctx, q.processing(worker), 1, jobID).Err()
		return Claim{}, ErrEmpty
	}
	return Claim{JobID: jobID, Worker: worker}, nil
}

// Heartbeat extends the visibility timeout on a held claim. A worker calls this
// periodically while processing a long job so the recovery sweep does not steal
// it.
func (q *RedisQueue) Heartbeat(ctx context.Context, c Claim) error {
	if err := q.rdb.PExpire(ctx, q.claim(c.JobID), q.visibility).Err(); err != nil {
		return fmt.Errorf("queue: heartbeat: %w", err)
	}
	return nil
}

// Ack marks a claimed job done: it is removed from the processing list, its claim
// key and known-marker are cleared. Idempotent.
func (q *RedisQueue) Ack(ctx context.Context, c Claim) error {
	pipe := q.rdb.Pipeline()
	pipe.LRem(ctx, q.processing(c.Worker), 1, c.JobID)
	pipe.Del(ctx, q.claim(c.JobID))
	pipe.SRem(ctx, knownSetKey, c.JobID)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("queue: ack: %w", err)
	}
	return nil
}

// Nack returns a claimed job to the pending list for another attempt (retryable
// failure). The claim key is released; the known-marker is retained so the job is
// still considered in-flight.
func (q *RedisQueue) Nack(ctx context.Context, c Claim) error {
	pipe := q.rdb.Pipeline()
	pipe.LRem(ctx, q.processing(c.Worker), 1, c.JobID)
	pipe.Del(ctx, q.claim(c.JobID))
	pipe.LPush(ctx, pendingKey, c.JobID)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("queue: nack: %w", err)
	}
	return nil
}

// Recover re-queues jobs stranded on a crashed worker's processing list: any id
// whose claim key has expired is moved back to pending. It returns the number of
// recovered jobs. Run it periodically and on worker startup.
func (q *RedisQueue) Recover(ctx context.Context, worker string) (int, error) {
	ids, err := q.rdb.LRange(ctx, q.processing(worker), 0, -1).Result()
	if err != nil {
		return 0, fmt.Errorf("queue: list processing: %w", err)
	}
	recovered := 0
	for _, jobID := range ids {
		exists, err := q.rdb.Exists(ctx, q.claim(jobID)).Result()
		if err != nil {
			return recovered, fmt.Errorf("queue: check claim: %w", err)
		}
		if exists == 1 {
			continue // still claimed (live worker); leave it
		}
		pipe := q.rdb.Pipeline()
		pipe.LRem(ctx, q.processing(worker), 1, jobID)
		pipe.LPush(ctx, pendingKey, jobID)
		if _, err := pipe.Exec(ctx); err != nil {
			return recovered, fmt.Errorf("queue: recover %s: %w", jobID, err)
		}
		recovered++
	}
	return recovered, nil
}

// Depth returns the number of pending (unclaimed) jobs — exposed for metrics.
func (q *RedisQueue) Depth(ctx context.Context) (int64, error) {
	n, err := q.rdb.LLen(ctx, pendingKey).Result()
	if err != nil {
		return 0, fmt.Errorf("queue: depth: %w", err)
	}
	return n, nil
}

func (q *RedisQueue) processing(worker string) string { return fmt.Sprintf(processingFmt, worker) }
func (q *RedisQueue) claim(jobID string) string       { return fmt.Sprintf(claimFmt, jobID) }
