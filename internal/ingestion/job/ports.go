package job

import (
	"context"

	"github.com/adverax/codeatlas/internal/ingestion/clone"
	"github.com/adverax/codeatlas/internal/observability/collector"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// Store is the persistence + outbox unit-of-work for IngestionJob (COMP-007 /
// COMP-016). Every method that changes job state also writes the corresponding
// outbox events in the SAME transaction (ADR-0011, no dual write). A single
// worker owns a job for its lifetime, so one writer produces that job's ordered
// event series (per-aggregate ordering).
type Store interface {
	// CreateJob persists a new pending job. It is idempotent on TriggerEventID:
	// a second create for the same trigger returns ErrDuplicateTrigger and does
	// not insert a duplicate job (idempotent consumption, at-least-once delivery).
	CreateJob(ctx context.Context, j *IngestionJob) error
	// LoadJob rehydrates a job by id, returning ErrJobNotFound when absent.
	LoadJob(ctx context.Context, jobID string) (*IngestionJob, error)
	// StartJob persists the running transition and writes the JobStarted event in
	// the same transaction — but only on a real pending→running transition. It
	// returns started=true when the event was written (fresh start), started=false
	// with a nil error on a janitor-reclaim re-entry of an already-running job (a
	// RESUME: no event, no metric), and ErrLostClaim when the job is already
	// terminal (no event). This makes job_started a single-emission lifecycle event
	// even on the crash-recovery path.
	StartJob(ctx context.Context, j *IngestionJob, started platformevents.Event) (fresh bool, err error)
	// SaveOutcome persists one file outcome row and its events atomically.
	SaveOutcome(ctx context.Context, jobID string, o FileOutcome, evts []platformevents.Event) error
	// CompleteJob persists the terminal transition and the completion event
	// (EVT-011 or EVT-012) atomically. The state UPDATE is guarded on the expected
	// status; a zero-row result means a lapsed claim was taken over by another
	// worker and CompleteJob returns ErrLostClaim (no event written).
	CompleteJob(ctx context.Context, j *IngestionJob, completion platformevents.Event) error
	// FailJob persists a hard-failed terminal transition (no snapshot; AC-045) and
	// writes the IngestionJobFailed event in the SAME transaction (ADR-0016) so a
	// hard failure always yields a terminal event. The state UPDATE is guarded on
	// the expected status; a zero-row result returns ErrLostClaim (no event).
	FailJob(ctx context.Context, j *IngestionJob, failed platformevents.Event) error
}

// Connection carries the secret-free repository coordinates the orchestrator
// needs to clone. TokenRef is an opaque reference resolved via CredentialResolver
// (the secret never travels in events or in this struct).
type Connection struct {
	RepositoryURL string
	Branch        string
	TokenRef      string
}

// ConnectionResolver returns a project's repository coordinates. The pg adapter
// reads the shared repository_connections config row read-only (no cross-context
// code import; no join). Used for POL-002 reindex where the trigger event does
// not carry the URL/branch.
type ConnectionResolver interface {
	Resolve(ctx context.Context, projectID string) (Connection, error)
}

// CredentialResolver maps a token_ref to a decrypted credential (the platform
// credential seam, internal/platform/credentials). The plaintext must not be
// logged.
type CredentialResolver interface {
	Resolve(ctx context.Context, tokenRef string) (string, error)
}

// ExclusionResolver returns a project's exclusion patterns (COMP-004). Empty
// means "use detector defaults".
type ExclusionResolver interface {
	Rules(ctx context.Context, projectID string) ([]string, error)
}

// SnapshotStore creates the snapshot a completed job references (INV-005). The
// returned id must be non-empty and reference a persisted snapshot.
type SnapshotStore interface {
	CreateSnapshot(ctx context.Context, projectID, jobID, commitHash string) (string, error)
}

// IndexRequest is the chunk+embed input for one candidate file. The content is
// supplied ONLY after the secret gate has passed (INV-008): a file with a
// detected secret never reaches the Indexer.
type IndexRequest struct {
	ProjectID string
	JobID     string
	Path      string
	Language  string
	Content   []byte
}

// IndexResult is the chunk+embed output for one file.
type IndexResult struct {
	ChunkCount        int
	EmbeddingsCreated int
	EmbeddingsReused  int
	ContentHash       string
}

// Indexer is the chunk + embed stage (CARD-005 fills this). It is a port so this
// card builds the orchestration without the parser/embedder. A returned
// *IndexError carries the stage (parser) for the FileFailed record (AC-046/048).
type Indexer interface {
	Index(ctx context.Context, req IndexRequest) (IndexResult, error)
}

// Cloner is re-exported from the clone package so wiring depends on one port set.
type Cloner = clone.Cloner

// Queue is the competing-consumer job queue surface the Consumer and Worker
// depend on (COMP-008). The Redis adapter in internal/ingestion/queue satisfies
// it; tests pass an in-memory fake.
type Queue interface {
	Enqueue(ctx context.Context, jobID string) error
}

// Observer is the observability emit surface (collector). The real
// *collector.Collector satisfies it; tests pass a no-op.
type Observer interface {
	IngestionJobStarted(ctx context.Context, projectID, jobID string)
	FileIndexed(ctx context.Context, projectID, path string)
	FileSkipped(ctx context.Context, projectID, path, reason string)
	FileFailed(ctx context.Context, projectID, path, reason string)
	// IngestionJobFailed records a job-level hard failure (e.g. clone failed before
	// any file ran; AC-045). Distinct from the per-file FileFailed metric.
	IngestionJobFailed(ctx context.Context, projectID, jobID, reason string)
	IngestionJobCompleted(ctx context.Context, projectID string, r collector.IngestionResult)
	IngestionJobPartiallyFailed(ctx context.Context, projectID string, r collector.IngestionResult)
}
