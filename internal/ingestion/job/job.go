// Package job holds the IngestionJob aggregate (AGG-002) and the Ingestion
// Orchestrator (COMP-007) of the CTX-002 Ingestion bounded context.
//
// The aggregate is the consistency boundary for one pipeline run: it tracks the
// lifecycle start → per-file ProcessFile → complete and enforces the three
// invariants from domain/aggregates.yml:
//
//   - INV-003: a terminal job (completed | partially_failed | failed) is frozen —
//     no further state transition is permitted.
//   - INV-004: every failed file is recorded with (file_path, parser,
//     error_message, timestamp) before the job may terminate.
//   - INV-005: a completed job carries a non-null snapshot_id.
//
// Invariants are enforced inside the aggregate (never in callers). The aggregate
// is pure domain: it imports no infrastructure. Orchestration, persistence, and
// event publication reach the outside world only through the ports in ports.go.
package job

import (
	"errors"
	"fmt"
	"time"
)

// Status is the IngestionJob lifecycle state.
type Status string

const (
	// StatusPending is a created-but-not-started job (queued for a worker).
	StatusPending Status = "pending"
	// StatusRunning is a job a worker has claimed and is processing.
	StatusRunning Status = "running"
	// StatusCompleted is a terminal success: all files processed, no failures.
	StatusCompleted Status = "completed"
	// StatusPartiallyFailed is a terminal end with ≥1 failed file (AC-047).
	StatusPartiallyFailed Status = "partially_failed"
	// StatusFailed is a terminal hard failure (e.g. clone failed; AC-045).
	StatusFailed Status = "failed"
)

// IsTerminal reports whether s is a frozen terminal state (INV-003).
func (s Status) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusPartiallyFailed, StatusFailed:
		return true
	default:
		return false
	}
}

// TriggerReason records why the job was started (POL-001 / POL-002).
type TriggerReason string

const (
	// TriggerRepositoryConnected is POL-001 (EVT-002 RepositoryConnected).
	TriggerRepositoryConnected TriggerReason = "repository_connected"
	// TriggerReindexTriggered is POL-002 (EVT-004 ReindexTriggered).
	TriggerReindexTriggered TriggerReason = "reindex_triggered"
)

// Outcome is the terminal result of processing one file.
type Outcome string

const (
	// OutcomeIndexed: the file was parsed, chunked and embedded (EVT-007).
	OutcomeIndexed Outcome = "indexed"
	// OutcomeSkipped: the file was excluded (EVT-008) — excluded path, binary,
	// empty, generated, or secret_detected.
	OutcomeSkipped Outcome = "skipped"
	// OutcomeFailed: the file errored during parse or embed (EVT-009).
	OutcomeFailed Outcome = "failed"
)

// Errors returned by the aggregate when an operation would violate an invariant.
var (
	// ErrTerminal signals an attempt to mutate a frozen terminal job (INV-003).
	ErrTerminal = errors.New("job: aggregate is in a terminal state")
	// ErrNotRunning signals a file outcome recorded against a non-running job.
	ErrNotRunning = errors.New("job: job is not running")
	// ErrSnapshotRequired signals a Complete with an empty snapshot_id (INV-005).
	ErrSnapshotRequired = errors.New("job: completed job requires a non-null snapshot_id")
	// ErrIncompleteFailureRecord signals a failed outcome missing a required field
	// (INV-004).
	ErrIncompleteFailureRecord = errors.New("job: failed file record is incomplete")
)

// FileOutcome is the immutable record of one processed file. For a failed
// outcome, Path, Parser, ErrorMessage and RecordedAt are all mandatory (INV-004).
type FileOutcome struct {
	Path         string
	Outcome      Outcome
	Language     string
	Parser       string
	SkipReason   string
	ErrorMessage string
	SecretType   string
	ChunkCount   int
	ContentHash  string
	RecordedAt   time.Time
}

// Counts aggregates per-outcome tallies for the completion event payload.
type Counts struct {
	FilesIndexed      int
	FilesSkipped      int
	FilesFailed       int
	ChunksCreated     int
	EmbeddingsCreated int
	EmbeddingsReused  int
}

// IngestionJob is the AGG-002 aggregate root.
type IngestionJob struct {
	id             string
	projectID      string
	triggerEventID string
	triggerReason  TriggerReason
	repositoryURL  string
	branch         string
	tokenRef       string
	commitHash     string

	status     Status
	snapshotID string
	counts     Counts
	outcomes   []FileOutcome

	createdAt   time.Time
	startedAt   time.Time
	completedAt time.Time
}

// NewParams are the immutable inputs to a new IngestionJob.
type NewParams struct {
	ID             string
	ProjectID      string
	TriggerEventID string
	TriggerReason  TriggerReason
	RepositoryURL  string
	Branch         string
	TokenRef       string
	Now            time.Time
}

// New constructs a pending IngestionJob. It validates the mandatory identity
// fields; per-file processing and completion happen via the methods below.
func New(p NewParams) (IngestionJob, error) {
	if p.ID == "" {
		return IngestionJob{}, errors.New("job: id is required")
	}
	if p.ProjectID == "" {
		return IngestionJob{}, errors.New("job: project_id is required")
	}
	if p.TriggerEventID == "" {
		return IngestionJob{}, errors.New("job: trigger_event_id is required")
	}
	switch p.TriggerReason {
	case TriggerRepositoryConnected, TriggerReindexTriggered:
	default:
		return IngestionJob{}, fmt.Errorf("job: unknown trigger reason %q", p.TriggerReason)
	}
	now := p.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return IngestionJob{
		id:             p.ID,
		projectID:      p.ProjectID,
		triggerEventID: p.TriggerEventID,
		triggerReason:  p.TriggerReason,
		repositoryURL:  p.RepositoryURL,
		branch:         p.Branch,
		tokenRef:       p.TokenRef,
		status:         StatusPending,
		createdAt:      now,
	}, nil
}

// RehydrateParams reconstructs a persisted IngestionJob from storage. It bypasses
// construction validation; the store is the source of truth.
type RehydrateParams struct {
	ID             string
	ProjectID      string
	TriggerEventID string
	TriggerReason  TriggerReason
	RepositoryURL  string
	Branch         string
	TokenRef       string
	CommitHash     string
	Status         Status
	SnapshotID     string
	Counts         Counts
	Outcomes       []FileOutcome
	CreatedAt      time.Time
	StartedAt      time.Time
	CompletedAt    time.Time
}

// Rehydrate rebuilds an aggregate from persisted state.
func Rehydrate(p RehydrateParams) IngestionJob {
	return IngestionJob{
		id:             p.ID,
		projectID:      p.ProjectID,
		triggerEventID: p.TriggerEventID,
		triggerReason:  p.TriggerReason,
		repositoryURL:  p.RepositoryURL,
		branch:         p.Branch,
		tokenRef:       p.TokenRef,
		commitHash:     p.CommitHash,
		status:         p.Status,
		snapshotID:     p.SnapshotID,
		counts:         p.Counts,
		outcomes:       append([]FileOutcome(nil), p.Outcomes...),
		createdAt:      p.CreatedAt,
		startedAt:      p.StartedAt,
		completedAt:    p.CompletedAt,
	}
}

// Accessors (read-only projections of internal state).

func (j *IngestionJob) ID() string                   { return j.id }
func (j *IngestionJob) ProjectID() string            { return j.projectID }
func (j *IngestionJob) TriggerEventID() string       { return j.triggerEventID }
func (j *IngestionJob) TriggerReason() TriggerReason { return j.triggerReason }
func (j *IngestionJob) RepositoryURL() string        { return j.repositoryURL }
func (j *IngestionJob) Branch() string               { return j.branch }
func (j *IngestionJob) TokenRef() string             { return j.tokenRef }
func (j *IngestionJob) CommitHash() string           { return j.commitHash }
func (j *IngestionJob) Status() Status               { return j.status }
func (j *IngestionJob) SnapshotID() string           { return j.snapshotID }
func (j *IngestionJob) Counts() Counts               { return j.counts }
func (j *IngestionJob) CreatedAt() time.Time         { return j.createdAt }
func (j *IngestionJob) StartedAt() time.Time         { return j.startedAt }
func (j *IngestionJob) CompletedAt() time.Time       { return j.completedAt }

// Outcomes returns a copy of the recorded per-file outcomes.
func (j *IngestionJob) Outcomes() []FileOutcome {
	return append([]FileOutcome(nil), j.outcomes...)
}

// FailedOutcomes returns the recorded failed-file records (INV-004 audit).
func (j *IngestionJob) FailedOutcomes() []FileOutcome {
	var out []FileOutcome
	for _, o := range j.outcomes {
		if o.Outcome == OutcomeFailed {
			out = append(out, o)
		}
	}
	return out
}

// Start transitions a pending job to running. It is rejected on a terminal job
// (INV-003) or a job already running.
func (j *IngestionJob) Start(commitHash string, now time.Time) error {
	if j.status.IsTerminal() {
		return ErrTerminal
	}
	if j.status == StatusRunning {
		return nil // idempotent: re-Start by the same worker is a no-op
	}
	j.status = StatusRunning
	j.commitHash = commitHash
	j.startedAt = stamp(now)
	return nil
}

// RecordIndexed records a successfully indexed file (EVT-007).
func (j *IngestionJob) RecordIndexed(o FileOutcome) error {
	if err := j.mutableForOutcome(); err != nil {
		return err
	}
	o.Outcome = OutcomeIndexed
	o.RecordedAt = stamp(o.RecordedAt)
	j.outcomes = append(j.outcomes, o)
	j.counts.FilesIndexed++
	j.counts.ChunksCreated += o.ChunkCount
	return nil
}

// RecordSkipped records a skipped file (EVT-008). skipReason is one of
// excluded|secret_detected|binary|generated|empty.
func (j *IngestionJob) RecordSkipped(o FileOutcome) error {
	if err := j.mutableForOutcome(); err != nil {
		return err
	}
	o.Outcome = OutcomeSkipped
	o.RecordedAt = stamp(o.RecordedAt)
	j.outcomes = append(j.outcomes, o)
	j.counts.FilesSkipped++
	return nil
}

// RecordFailed records a failed file (EVT-009). It enforces INV-004: a failed
// record must carry file_path, parser and error_message; the timestamp is
// stamped if unset. An incomplete record is rejected so the invariant cannot be
// violated before completion.
func (j *IngestionJob) RecordFailed(o FileOutcome) error {
	if err := j.mutableForOutcome(); err != nil {
		return err
	}
	if o.Path == "" || o.Parser == "" || o.ErrorMessage == "" {
		return fmt.Errorf("%w: path=%q parser=%q error=%q",
			ErrIncompleteFailureRecord, o.Path, o.Parser, o.ErrorMessage)
	}
	o.Outcome = OutcomeFailed
	o.RecordedAt = stamp(o.RecordedAt)
	j.outcomes = append(j.outcomes, o)
	j.counts.FilesFailed++
	return nil
}

// AddEmbeddingCounts records embedding tallies produced for a file (split from
// RecordIndexed so the chunk/embed adapter can report reuse vs. new).
func (j *IngestionJob) AddEmbeddingCounts(created, reused int) error {
	if err := j.mutableForOutcome(); err != nil {
		return err
	}
	j.counts.EmbeddingsCreated += created
	j.counts.EmbeddingsReused += reused
	return nil
}

// Complete terminates a running job after all files are processed (CMD-008).
// It enforces INV-005 (snapshot_id required) and chooses the terminal status:
// partially_failed when ≥1 file failed (AC-047), otherwise completed. INV-004 is
// already guaranteed because every failed file was validated at RecordFailed.
func (j *IngestionJob) Complete(snapshotID string, now time.Time) (Status, error) {
	if j.status.IsTerminal() {
		return j.status, ErrTerminal
	}
	if j.status != StatusRunning {
		return j.status, ErrNotRunning
	}
	if snapshotID == "" {
		return j.status, ErrSnapshotRequired
	}
	j.snapshotID = snapshotID
	j.completedAt = stamp(now)
	if j.counts.FilesFailed > 0 {
		j.status = StatusPartiallyFailed
	} else {
		j.status = StatusCompleted
	}
	return j.status, nil
}

// Fail terminates the job as a hard failure (no snapshot) — e.g. the clone
// failed before any file could be processed (AC-045). INV-005 does not apply to a
// failed job. A terminal job is frozen (INV-003).
func (j *IngestionJob) Fail(now time.Time) error {
	if j.status.IsTerminal() {
		return ErrTerminal
	}
	j.status = StatusFailed
	j.completedAt = stamp(now)
	return nil
}

// mutableForOutcome guards per-file recording: only a running job accepts
// outcomes, and a terminal job is frozen (INV-003).
func (j *IngestionJob) mutableForOutcome() error {
	if j.status.IsTerminal() {
		return ErrTerminal
	}
	if j.status != StatusRunning {
		return ErrNotRunning
	}
	return nil
}

func stamp(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t
}
