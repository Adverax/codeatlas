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

// PrevSnapshot identifies the most recent completed snapshot of a project — the
// baseline an incremental reindex (FR-014) diffs the new commit against.
type PrevSnapshot struct {
	SnapshotID string
	JobID      string
	CommitHash string
}

// PruneParams drives a retention prune (CMD-014, ADR-0018) at the end of a reindex.
type PruneParams struct {
	ProjectID      string
	JobID          string // the reindex job — correlation/causation for StaleChunkPruned
	NewSnapshotID  string // the active snapshot that supersedes pruned ones
	TriggerEventID string
	// Keep is how many most-recent snapshots to retain (the active one + Keep-1
	// prior). Values < 1 are clamped to 1 by the adapter (never prune the active
	// snapshot).
	Keep int
}

// PruneStats reports what a retention prune removed.
type PruneStats struct {
	PrunedSnapshots int
	PrunedChunks    int
}

// ReindexStore is the COMP-014 surface the orchestrator uses for incremental
// reindex (FR-014, ADR-0005) and bounded-retention stale-chunk pruning (CMD-014,
// ADR-0018). It is OPTIONAL: a nil ReindexStore makes the orchestrator full-index
// every file with no retention pruning (the CARD-004/005 baseline behaviour). The
// chunk store (internal/ingestion/store) satisfies it; all reads/writes stay within
// CTX-002's own tables (no cross-context join, NFR-007).
type ReindexStore interface {
	// PreviousSnapshot returns the latest completed snapshot of a project, excluding
	// excludeJobID (the in-flight job). found=false means the project has no prior
	// snapshot (first index) and the run does a full index.
	PreviousSnapshot(ctx context.Context, projectID, excludeJobID string) (snap PrevSnapshot, found bool, err error)
	// PriorFileHashes returns file_path → file content_hash for every file the
	// previous job indexed: the per-file delta baseline (ADR-0005). A file whose
	// fresh content hashes to the same value is unchanged and carried forward.
	PriorFileHashes(ctx context.Context, prevJobID string) (map[string]string, error)
	// CarryForwardFile links the previous job's chunks for ONE unchanged file path to
	// newJobID so the new snapshot contains them WITHOUT re-embedding (FR-017,
	// NFR-006: zero EXT-003 calls, zero new chunk rows). Returns the chunk count
	// carried forward.
	CarryForwardFile(ctx context.Context, newJobID, prevJobID, filePath string) (int, error)
	// CarryForwardAll links ALL of the previous job's chunks to newJobID — the
	// same-commit fast path (AC-040/AC-082): the new snapshot mirrors the prior one
	// with zero new chunks and zero embedding calls.
	CarryForwardAll(ctx context.Context, newJobID, prevJobID string) (int, error)
	// CopyFileOutcomes copies the previous job's INDEXED file-outcome rows to newJobID
	// (outcome=indexed, with the prior content_hash and chunk_count) WITHOUT emitting
	// any FileIndexed event. The same-commit fast path uses it so a carried-forward
	// snapshot still owns a COMPLETE per-file delta baseline for the NEXT reindex
	// (FR-014); otherwise a second consecutive reindex would find every file missing
	// from the baseline and needlessly re-chunk it. Idempotent (ON CONFLICT DO
	// NOTHING). Returns the number of outcome rows copied.
	CopyFileOutcomes(ctx context.Context, newJobID, prevJobID string) (int, error)
	// PruneStaleChunks enforces bounded N-snapshot retention: it marks snapshots
	// older than the window pruned and deletes the chunks they orphan (no longer
	// referenced by any retained snapshot), emitting StaleChunkPruned per pruned
	// snapshot via the outbox in the SAME transaction. It is idempotent.
	PruneStaleChunks(ctx context.Context, p PruneParams) (PruneStats, error)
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
	// StaleChunkPruned records a retention prune (CMD-014): snapshots that fell out
	// of the retention window and the chunks they orphaned were removed.
	StaleChunkPruned(ctx context.Context, projectID string, snapshots, chunks int)
}
