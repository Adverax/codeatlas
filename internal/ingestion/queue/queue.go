// Package queue implements the Job Queue Adapter (COMP-008, ADR-0015) of CTX-002.
//
// IngestionJob ids land on a durable Redis list and N stateless worker replicas
// compete to claim them (the competing-consumers pattern). A claim is atomic and
// idempotent:
//
//   - The claim script atomically RPOPs a job id off the pending list and records
//     it in a single SHARED processing ZSET scored by its claim deadline
//     (now+visibility), with the owning worker tracked in a parallel hash. So
//     exactly one worker takes each id even under contention.
//   - The deadline IS the visibility timeout. A periodic janitor
//     (ReclaimExpired) sweeps the ZSET for entries whose deadline has passed —
//     regardless of which worker made the claim — and re-queues them to the
//     pending list. This is independent of any ephemeral worker id, so a
//     hard-crashed worker (new PID/host on restart) no longer strands its
//     in-flight jobs (NFR-008). A redelivered job is deduplicated downstream by
//     the IngestionJob trigger_event_id uniqueness, the per-file (job_id,
//     file_path) UNIQUE backstop, and the DB single-writer status guards.
//
// On re-queue (janitor) or retry (Nack) the job's known-marker is CLEARED so a
// fresh Enqueue or a new ReindexTriggered can legitimately re-queue it;
// idempotency comes from the DB, never from a marker that blocks re-queue.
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
	pendingKey    = "ingestion:jobs:pending"    // LIST: ids awaiting a worker
	knownSetKey   = "ingestion:jobs:known"      // SET: Enqueue idempotency marker
	processingKey = "ingestion:jobs:processing" // ZSET: in-flight id -> claim deadline (unix ms)
	ownersKey     = "ingestion:jobs:owners"     // HASH: in-flight id -> owning worker
)

// ErrEmpty is returned by Claim when no job became available within the poll
// window (a normal idle condition, not an error to log loudly).
var ErrEmpty = errors.New("queue: no job available")

// claimScript atomically pops a pending id and registers it in the shared
// processing ZSET (scored by deadline) + owners hash. Returning both in one
// script makes the claim lossless: a crash cannot drop the id between the pop and
// the registration.
// KEYS: 1=pending 2=processing 3=owners  ARGV: 1=deadline(ms) 2=worker
var claimScript = redis.NewScript(`
local jobID = redis.call('RPOP', KEYS[1])
if not jobID then return false end
redis.call('ZADD', KEYS[2], ARGV[1], jobID)
redis.call('HSET', KEYS[3], jobID, ARGV[2])
return jobID
`)

// reclaimScript re-queues one expired in-flight id, re-checking the deadline
// under the script's atomicity so it never races a concurrent Heartbeat (which
// extends the deadline) or Ack (which removes the entry). It also clears the
// known-marker so a fresh Enqueue can re-queue the job.
// KEYS: 1=processing 2=owners 3=known 4=pending  ARGV: 1=now(ms) 2=jobID
var reclaimScript = redis.NewScript(`
local score = redis.call('ZSCORE', KEYS[1], ARGV[2])
if not score then return 0 end
if tonumber(score) > tonumber(ARGV[1]) then return 0 end
redis.call('ZREM', KEYS[1], ARGV[2])
redis.call('HDEL', KEYS[2], ARGV[2])
redis.call('SREM', KEYS[3], ARGV[2])
redis.call('LPUSH', KEYS[4], ARGV[2])
return 1
`)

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
	// Visibility is how long a claim is held before the janitor may reclaim it.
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

// Visibility reports the configured claim visibility timeout (exposed so the
// janitor interval can be derived from it).
func (q *RedisQueue) Visibility() time.Duration { return q.visibility }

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

// Claim polls up to the poll window for a pending job, atomically moving it into
// the shared processing ZSET with a fresh deadline. It returns ErrEmpty when
// nothing was available so the caller can loop and re-check ctx (graceful
// shutdown). worker identifies the claiming replica.
func (q *RedisQueue) Claim(ctx context.Context, worker string) (Claim, error) {
	deadline := time.Now().Add(q.pollBlock)
	step := q.pollBlock
	if step > 100*time.Millisecond {
		step = 100 * time.Millisecond
	}
	for {
		if ctx.Err() != nil {
			return Claim{}, ctx.Err()
		}
		score := time.Now().Add(q.visibility).UnixMilli()
		res, err := claimScript.Run(ctx, q.rdb,
			[]string{pendingKey, processingKey, ownersKey}, score, worker).Result()
		switch {
		case errors.Is(err, redis.Nil):
			// empty: fall through to the poll wait below
		case err != nil:
			return Claim{}, fmt.Errorf("queue: claim: %w", err)
		default:
			jobID, _ := res.(string)
			return Claim{JobID: jobID, Worker: worker}, nil
		}
		if !time.Now().Add(step).Before(deadline) {
			return Claim{}, ErrEmpty
		}
		timer := time.NewTimer(step)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Claim{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// Heartbeat extends the claim deadline on a held claim. A worker calls this
// periodically while processing a long job so the janitor does not reclaim it.
func (q *RedisQueue) Heartbeat(ctx context.Context, c Claim) error {
	score := time.Now().Add(q.visibility).UnixMilli()
	// XX: only update an existing member, so a heartbeat never resurrects a job
	// the janitor already reclaimed.
	if err := q.rdb.ZAddXX(ctx, processingKey, redis.Z{Score: float64(score), Member: c.JobID}).Err(); err != nil {
		return fmt.Errorf("queue: heartbeat: %w", err)
	}
	return nil
}

// Ack marks a claimed job done: it is removed from the processing ZSET, its owner
// entry and known-marker are cleared. Idempotent.
func (q *RedisQueue) Ack(ctx context.Context, c Claim) error {
	pipe := q.rdb.Pipeline()
	pipe.ZRem(ctx, processingKey, c.JobID)
	pipe.HDel(ctx, ownersKey, c.JobID)
	pipe.SRem(ctx, knownSetKey, c.JobID)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("queue: ack: %w", err)
	}
	return nil
}

// Nack returns a claimed job to the pending list for another attempt (retryable
// failure). The processing entry and owner are cleared and the known-marker is
// dropped so a fresh enqueue can also re-queue it (idempotency is the DB's job).
func (q *RedisQueue) Nack(ctx context.Context, c Claim) error {
	pipe := q.rdb.Pipeline()
	pipe.ZRem(ctx, processingKey, c.JobID)
	pipe.HDel(ctx, ownersKey, c.JobID)
	pipe.SRem(ctx, knownSetKey, c.JobID)
	pipe.LPush(ctx, pendingKey, c.JobID)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("queue: nack: %w", err)
	}
	return nil
}

// ReclaimExpired is the janitor sweep: every in-flight job whose claim deadline
// has passed is re-queued to pending (and its known-marker cleared), regardless of
// which worker claimed it. It returns the number of reclaimed jobs. Run it
// periodically (interval < visibility) from the worker process.
func (q *RedisQueue) ReclaimExpired(ctx context.Context, now time.Time) (int, error) {
	nowMillis := now.UnixMilli()
	ids, err := q.rdb.ZRangeByScore(ctx, processingKey, &redis.ZRangeBy{
		Min: "-inf",
		Max: fmt.Sprintf("%d", nowMillis),
	}).Result()
	if err != nil {
		return 0, fmt.Errorf("queue: list expired: %w", err)
	}
	reclaimed := 0
	for _, jobID := range ids {
		n, err := reclaimScript.Run(ctx, q.rdb,
			[]string{processingKey, ownersKey, knownSetKey, pendingKey}, nowMillis, jobID).Int()
		if err != nil {
			return reclaimed, fmt.Errorf("queue: reclaim %s: %w", jobID, err)
		}
		reclaimed += n
	}
	return reclaimed, nil
}

// Depth returns the number of pending (unclaimed) jobs — exposed for metrics.
func (q *RedisQueue) Depth(ctx context.Context) (int64, error) {
	n, err := q.rdb.LLen(ctx, pendingKey).Result()
	if err != nil {
		return 0, fmt.Errorf("queue: depth: %w", err)
	}
	return n, nil
}
