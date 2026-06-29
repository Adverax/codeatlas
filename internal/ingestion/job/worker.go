package job

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/queue"
)

// ClaimQueue is the worker's view of the competing-consumer queue (COMP-008): it
// claims one job at a time, heartbeats to retain the claim, and acks/nacks on
// completion. The Redis adapter satisfies it.
type ClaimQueue interface {
	Claim(ctx context.Context, worker string) (queue.Claim, error)
	Heartbeat(ctx context.Context, c queue.Claim) error
	Ack(ctx context.Context, c queue.Claim) error
	Nack(ctx context.Context, c queue.Claim) error
	Recover(ctx context.Context, worker string) (int, error)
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

// Run claims and processes jobs until ctx is cancelled, returning ctx.Err() on
// shutdown. On startup it recovers any jobs stranded by a previous crash of this
// replica id. A claim/processing error is logged and the loop continues (the
// queue redelivers via visibility timeout) — a single bad job never kills the
// worker.
func (w *Worker) Run(ctx context.Context) error {
	if n, err := w.queue.Recover(ctx, w.id); err != nil {
		w.logger.Warn("queue recovery failed", slog.Any("error", err))
	} else if n > 0 {
		w.logger.Info("recovered stranded jobs", slog.Int("count", n))
	}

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
func (w *Worker) process(ctx context.Context, claim queue.Claim) {
	hbCtx, stopHB := context.WithCancel(ctx)
	defer stopHB()
	go w.beat(hbCtx, claim)

	err := w.orchestrator.Run(ctx, claim.JobID)
	stopHB()

	if err != nil {
		w.logger.Error("job processing failed; requeueing",
			slog.String("job_id", claim.JobID), slog.Any("error", err))
		if nerr := w.queue.Nack(context.WithoutCancel(ctx), claim); nerr != nil {
			w.logger.Error("nack failed", slog.String("job_id", claim.JobID), slog.Any("error", nerr))
		}
		return
	}
	if aerr := w.queue.Ack(context.WithoutCancel(ctx), claim); aerr != nil {
		w.logger.Error("ack failed", slog.String("job_id", claim.JobID), slog.Any("error", aerr))
	}
}

func (w *Worker) beat(ctx context.Context, claim queue.Claim) {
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
