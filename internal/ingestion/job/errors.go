package job

import (
	"errors"
	"fmt"
)

// ErrDuplicateTrigger is returned by Store.CreateJob when a job already exists
// for a trigger event id — the signal that an at-least-once-delivered trigger is
// a duplicate and must not start a second job (idempotent consumption).
var ErrDuplicateTrigger = errors.New("job: a job already exists for this trigger event")

// ErrJobNotFound is returned by Store.LoadJob for an unknown job id.
var ErrJobNotFound = errors.New("job: job not found")

// ErrLostClaim is returned by a Store state-transition (StartJob, SaveOutcome,
// CompleteJob, FailJob) when its optimistic WHERE-guard affects zero rows: the
// job is no longer in the status this worker expected, meaning another worker has
// taken over (or already terminated) it after a lapsed-claim re-queue. The
// orchestrator aborts this worker's processing WITHOUT emitting any further event,
// so the DB row is the single authority for one writer per job (Redis is only the
// optimization). It is never returned to the queue as a retryable failure.
var ErrLostClaim = errors.New("job: lost claim (job advanced by another worker)")

// IndexError lets the Indexer port tell the orchestrator which pipeline stage
// failed so the FileFailed record carries the correct parser label (AC-046:
// parser=go_ast for a parse error; AC-048: parser=embedding for an embed error).
type IndexError struct {
	// Parser identifies the failing stage (e.g. "go_ast", "embedding").
	Parser string
	// Err is the underlying cause.
	Err error
}

func (e *IndexError) Error() string {
	return fmt.Sprintf("%s: %v", e.Parser, e.Err)
}

func (e *IndexError) Unwrap() error { return e.Err }

// parserOf extracts the parser label from an Index error, defaulting to
// "indexer" when the adapter did not classify the stage.
func parserOf(err error) string {
	var ie *IndexError
	if errors.As(err, &ie) && ie.Parser != "" {
		return ie.Parser
	}
	return "indexer"
}
