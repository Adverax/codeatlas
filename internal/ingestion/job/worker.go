package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/queue"
)

// ClaimQueue is the worker's view of the competing-consumer queue (COMP-008): it
// claims one job at a time, heartbeats to retain the claim, and acks/nacks on
// completion. The Redis adapter satisfies it. Crash recovery is NOT a worker
// concern: a separate janitor (app/worker) sweeps the shared processing structure
// for lapsed claims independent of any worker id (ADR-0015 visibility timeout).
type ClaimQueue interface {
	Claim(ctx context.Context, worker string) (queue.Claim, error)
	Heartbeat(ctx context.Context, c queue.Claim) error
	Ack(ctx context.Context, c queue.Claim) error
	Nack(ctx context.Context, c queue.Claim) error
}

// PoolMetrics observes worker-pool utilisation and throughput (NFR-008
// observability). A worker calls JobStarted when it begins processing a claimed
// job and JobFinished when it is done (acked reports the terminal outcome). All
// methods must be safe for concurrent use and non-blocking; a nil PoolMetrics
// disables instrumentation.
type PoolMetrics interface {
	JobStarted()
	JobFinished(acked bool)
}

// Worker is a stateless ingestion worker replica. It claims jobs from the queue
// and runs them through the Orchestrator. Because one worker owns a claimed job
// for its whole lifetime, that job's ordered series of outbox events is produced
// by a single writer (per-aggregate ordering guarantee, see Worktree notes).
type Worker struct {
	id           string
	queue        ClaimQueue
	orchestrator *Orchestrator
	heartbeat    time.Duration
	logger       *slog.Logger
	metrics      PoolMetrics
}

// NewWorker builds a worker. id identifies this replica (e.g. hostname+pid);
// heartbeat is how often a long-running claim is refreshed (must be shorter than
// the queue's visibility timeout).
func NewWorker(id string, q ClaimQueue, orch *Orchestrator, heartbeat time.Duration, logger *slog.Logger) *Worker {
	if heartbeat <= 0 {
		heartbeat = 30 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Worker{id: id, queue: q, orchestrator: orch, heartbeat: heartbeat, logger: logger}
}

// SetMetrics attaches a PoolMetrics observer for utilisation/throughput gauges
// (NFR-008). It is intended to be called once during pool wiring before Run; a
// nil m leaves the worker uninstrumented.
func (w *Worker) SetMetrics(m PoolMetrics) { w.metrics = m }

// Run claims and processes jobs until ctx is cancelled, returning ctx.Err() on
// shutdown. Crash recovery is handled by the janitor (app/worker), not here: a
// hard-crashed worker's in-flight jobs are reclaimed once their visibility
// deadline lapses, independent of this replica's id. A claim/processing error is
// logged and the loop continues — a single bad job never kills the worker.
func (w *Worker) Run(ctx context.Context) error {
	w.logger.Info("ingestion worker started", slog.String("worker_id", w.id))
	for {
		if ctx.Err() != nil {
			w.logger.Info("ingestion worker stopped", slog.Any("reason", ctx.Err()))
			return ctx.Err()
		}
		claim, err := w.queue.Claim(ctx, w.id)
		if errors.Is(err, queue.ErrEmpty) {
			continue // idle: poll again (ctx checked at loop top)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			w.logger.Error("claim failed", slog.Any("error", err))
			continue
		}
		w.process(ctx, claim)
	}
}

// process runs one claimed job with a heartbeat keeping the claim alive. A
// retryable error nacks the job back to the queue; success (terminal job) acks it.
//
// JobStarted/JobFinished gauge calls are balanced via defer so the gauges are
// correct on every exit path (normal return, error return, and panic). A
// job-level panic (in the orchestration steps: clone, detect, complete) is
// recovered here — it is logged, the claim is nacked so the janitor can
// re-queue it, and the worker loop continues so sibling workers are unaffected.
func (w *Worker) process(ctx context.Context, claim queue.Claim) {
	if w.metrics != nil {
		w.metrics.JobStarted()
	}
	// acked tracks the terminal outcome so the deferred JobFinished call carries
	// the right label on every exit path.
	acked := false
	defer func() {
		if w.metrics != nil {
			w.metrics.JobFinished(acked)
		}
	}()
	// Job-level panic recovery (second defer; runs before the JobFinished defer
	// above due to LIFO ordering). A panic propagated from orchestrator.Run
	// (clone / detect.Walk / CreateSnapshot / complete) must not crash the worker
	// process or its sibling workers. We recover, log with the job id (no
	// secrets), nack the claim so it is re-queued by the janitor (ADR-0015), and
	// allow the worker loop to continue.
	defer func() {
		if r := recover(); r != nil {
			w.logger.Error("job-level panic recovered; requeueing",
				slog.String("job_id", claim.JobID),
				slog.Any("panic", fmt.Sprintf("%v", r)))
			nackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if nerr := w.queue.Nack(nackCtx, claim); nerr != nil {
				w.logger.Error("nack after panic failed",
					slog.String("job_id", claim.JobID), slog.Any("error", nerr))
			}
		}
	}()

	hbCtx, stopHB := context.WithCancel(ctx)
	defer stopHB()
	go w.beat(hbCtx, claim)

	err := w.orchestrator.Run(ctx, claim.JobID)
	stopHB()

	if err != nil {
		w.logger.Error("job processing failed; requeueing",
			slog.String("job_id", claim.JobID), slog.Any("error", err))
		// WithoutCancel so the nack still runs after ctx is cancelled (shutdown),
		// but WithTimeout bounds it so an unresponsive Redis cannot hang the drain.
		nackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if nerr := w.queue.Nack(nackCtx, claim); nerr != nil {
			w.logger.Error("nack failed", slog.String("job_id", claim.JobID), slog.Any("error", nerr))
		}
		return
	}
	acked = true
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if aerr := w.queue.Ack(ackCtx, claim); aerr != nil {
		w.logger.Error("ack failed", slog.String("job_id", claim.JobID), slog.Any("error", aerr))
	}
}

func (w *Worker) beat(ctx context.Context, claim queue.Claim) {
	// A panic in Heartbeat (or in the ticker machinery) must not crash the
	// worker process; the job's claim will simply lapse and the janitor reclaims
	// it (ADR-0015). Log and let the goroutine exit cleanly.
	defer func() {
		if r := recover(); r != nil {
			w.logger.Error("heartbeat panic recovered",
				slog.String("job_id", claim.JobID),
				slog.Any("panic", fmt.Sprintf("%v", r)))
		}
	}()
	ticker := time.NewTicker(w.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.queue.Heartbeat(ctx, claim); err != nil {
				w.logger.Warn("heartbeat failed", slog.String("job_id", claim.JobID), slog.Any("error", err))
			}
		}
	}
}
