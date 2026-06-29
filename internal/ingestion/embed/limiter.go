package embed

import "context"

// CallLimiter bounds the number of concurrent EXT-003 provider calls in flight at
// once. A single CallLimiter shared across every Generate invocation makes the
// total fan-out to the embedding provider a process-wide ceiling, independent of
// how many files/jobs/workers run in parallel (ADR-0015 provider rate-limit
// safety). Implementations must be safe for concurrent use.
type CallLimiter interface {
	// Acquire blocks until a slot is free or ctx is done. On ctx cancellation it
	// returns ctx.Err() and the caller MUST NOT call Release.
	Acquire(ctx context.Context) error
	// Release returns a previously acquired slot. It must be called exactly once
	// per successful Acquire.
	Release()
}

// semaphore is a counting-semaphore CallLimiter backed by a buffered channel.
type semaphore struct {
	slots chan struct{}
}

// NewSemaphore returns a CallLimiter that admits at most n concurrent provider
// calls. A non-positive n returns nil (unlimited) so callers can pass the result
// straight into Options.Limiter to mean "no global cap".
func NewSemaphore(n int) CallLimiter {
	if n <= 0 {
		return nil
	}
	return &semaphore{slots: make(chan struct{}, n)}
}

// Acquire takes a slot, blocking until one is free or ctx is cancelled.
func (s *semaphore) Acquire(ctx context.Context) error {
	select {
	case s.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Release returns a slot to the pool.
func (s *semaphore) Release() {
	select {
	case <-s.slots:
	default:
		// Release without a matching Acquire is a programming error; ignore rather
		// than panic so telemetry never takes down the pipeline.
	}
}
