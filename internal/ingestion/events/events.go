// Package events is the Ingestion Event Publisher (COMP-016) of CTX-002.
//
// It owns the CTX-002 event-type naming convention and payload shapes for the
// IngestionJob lifecycle and per-file outcomes, and builds platform outbox
// events that the persistence adapter writes in the SAME transaction as the job
// state change (ADR-0011, no dual write). Every payload follows domain/events.yml.
//
// Security invariant (INV-008, NFR-005): SecretDetected carries only file_path
// and secret_type — never the secret value. The builder has no parameter through
// which a secret value could be passed.
package events

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// aggregateType is the AGG-002 aggregate type stamped on every CTX-002 event.
const aggregateType = "IngestionJob"

// Event type routing keys (subscribers register against these).
const (
	TypeIngestionJobStarted         = "ingestion.job_started"          // EVT-006
	TypeFileIndexed                 = "ingestion.file_indexed"         // EVT-007
	TypeFileSkipped                 = "ingestion.file_skipped"         // EVT-008
	TypeFileFailed                  = "ingestion.file_failed"          // EVT-009
	TypeSecretDetected              = "ingestion.secret_detected"      // EVT-010
	TypeIngestionJobCompleted       = "ingestion.job_completed"        // EVT-011
	TypeIngestionJobPartiallyFailed = "ingestion.job_partially_failed" // EVT-012
	TypeIngestionJobFailed          = "ingestion.job_failed"           // ADR-0016
	TypeStaleChunkPruned            = "ingestion.stale_chunk_pruned"   // CMD-014
)

// --- Payload shapes (domain/events.yml) ---

type JobStartedPayload struct {
	JobID         string    `json:"job_id"`
	ProjectID     string    `json:"project_id"`
	CommitHash    string    `json:"commit_hash"`
	Branch        string    `json:"branch"`
	TriggerReason string    `json:"trigger_reason"`
	StartedAt     time.Time `json:"started_at"`
}

type FileIndexedPayload struct {
	JobID           string    `json:"job_id"`
	FilePath        string    `json:"file_path"`
	Language        string    `json:"language"`
	ChunkCount      int       `json:"chunk_count"`
	EmbeddingReused bool      `json:"embedding_reused"`
	ContentHash     string    `json:"content_hash"`
	IndexedAt       time.Time `json:"indexed_at"`
}

type FileSkippedPayload struct {
	JobID      string    `json:"job_id"`
	FilePath   string    `json:"file_path"`
	SkipReason string    `json:"skip_reason"` // excluded|secret_detected|binary|generated|empty
	SkippedAt  time.Time `json:"skipped_at"`
}

type FileFailedPayload struct {
	JobID        string    `json:"job_id"`
	FilePath     string    `json:"file_path"`
	Parser       string    `json:"parser"`
	ErrorMessage string    `json:"error_message"`
	FailedAt     time.Time `json:"failed_at"`
}

// SecretDetectedPayload deliberately has NO field for the secret value
// (INV-008). secret_type is one of api_key|private_key|password|token|
// certificate|env_file.
type SecretDetectedPayload struct {
	JobID      string    `json:"job_id"`
	FilePath   string    `json:"file_path"`
	SecretType string    `json:"secret_type"`
	DetectedAt time.Time `json:"detected_at"`
}

type JobCompletedPayload struct {
	JobID             string    `json:"job_id"`
	ProjectID         string    `json:"project_id"`
	SnapshotID        string    `json:"snapshot_id"`
	FilesIndexed      int       `json:"files_indexed"`
	FilesSkipped      int       `json:"files_skipped"`
	FilesFailed       int       `json:"files_failed"`
	ChunksCreated     int       `json:"chunks_created"`
	EmbeddingsCreated int       `json:"embeddings_created"`
	EmbeddingsReused  int       `json:"embeddings_reused"`
	CompletedAt       time.Time `json:"completed_at"`
}

type JobPartiallyFailedPayload struct {
	JobID             string             `json:"job_id"`
	ProjectID         string             `json:"project_id"`
	SnapshotID        string             `json:"snapshot_id"`
	FilesIndexed      int                `json:"files_indexed"`
	FilesSkipped      int                `json:"files_skipped"`
	FilesFailed       int                `json:"files_failed"`
	FailedFileRecords []FailedFileRecord `json:"failed_file_records"`
	CompletedAt       time.Time          `json:"completed_at"`
}

// JobFailedPayload is the terminal hard-failure event (ADR-0016
// event_driven_status). It is emitted when a job cannot run at all — e.g. the
// clone, exclusion resolve, structure walk, or snapshot create failed before the
// job could complete — so a subscriber (CTX-001) can transition the project out of
// its "running" state instead of hanging forever. It carries no secret value.
type JobFailedPayload struct {
	JobID         string    `json:"job_id"`
	ProjectID     string    `json:"project_id"`
	TriggerReason string    `json:"trigger_reason"`
	ErrorMessage  string    `json:"error_message"`
	FailedAt      time.Time `json:"failed_at"`
}

// StaleChunkPrunedPayload is the CMD-014 outcome (ADR-0018 bounded retention): an
// older snapshot fell out of the retention window and the chunks it solely
// referenced (no longer present in any retained snapshot — typically deleted or
// replaced files) were pruned from PostgreSQL. It carries no chunk content, only
// the pruned chunk ids. SnapshotIDOld is the pruned snapshot; SnapshotIDNew is the
// reindex's active snapshot that superseded it.
type StaleChunkPrunedPayload struct {
	ProjectID      string    `json:"project_id"`
	SnapshotIDOld  string    `json:"snapshot_id_old"`
	SnapshotIDNew  string    `json:"snapshot_id_new"`
	PrunedChunkIDs []string  `json:"pruned_chunk_ids"`
	Count          int       `json:"count"`
	PrunedAt       time.Time `json:"pruned_at"`
}

// FailedFileRecord is the INV-004 audit record embedded in EVT-012.
type FailedFileRecord struct {
	FilePath     string    `json:"file_path"`
	Parser       string    `json:"parser"`
	ErrorMessage string    `json:"error_message"`
	FailedAt     time.Time `json:"failed_at"`
}

// Builder builds CTX-002 outbox events for one job. It stamps a stable
// correlation_id (the job id) on every event so the whole ordered series of one
// IngestionJob is correlatable, and threads causation from the trigger event.
type Builder struct {
	jobID         string
	correlationID string
	causationID   string
}

// NewBuilder returns a Builder for the given job. triggerEventID becomes the
// causation_id of the JobStarted event (the event that caused this job).
func NewBuilder(jobID, triggerEventID string) *Builder {
	return &Builder{jobID: jobID, correlationID: jobID, causationID: triggerEventID}
}

func (b *Builder) newEvent(eventType string, payload any) (platformevents.Event, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return platformevents.Event{}, fmt.Errorf("ingestion/events: marshal %s payload: %w", eventType, err)
	}
	return platformevents.Event{
		EventID:       uuid.NewString(),
		EventType:     eventType,
		EventVersion:  1,
		AggregateType: aggregateType,
		AggregateID:   b.jobID,
		Payload:       raw,
		CorrelationID: b.correlationID,
		CausationID:   b.causationID,
		OccurredAt:    time.Now().UTC(),
	}, nil
}

// JobStarted builds EVT-006.
func (b *Builder) JobStarted(p JobStartedPayload) (platformevents.Event, error) {
	return b.newEvent(TypeIngestionJobStarted, p)
}

// FileIndexed builds EVT-007.
func (b *Builder) FileIndexed(p FileIndexedPayload) (platformevents.Event, error) {
	return b.newEvent(TypeFileIndexed, p)
}

// FileSkipped builds EVT-008.
func (b *Builder) FileSkipped(p FileSkippedPayload) (platformevents.Event, error) {
	return b.newEvent(TypeFileSkipped, p)
}

// FileFailed builds EVT-009.
func (b *Builder) FileFailed(p FileFailedPayload) (platformevents.Event, error) {
	return b.newEvent(TypeFileFailed, p)
}

// SecretDetected builds EVT-010. The payload carries no secret value (INV-008).
func (b *Builder) SecretDetected(p SecretDetectedPayload) (platformevents.Event, error) {
	return b.newEvent(TypeSecretDetected, p)
}

// JobCompleted builds EVT-011.
func (b *Builder) JobCompleted(p JobCompletedPayload) (platformevents.Event, error) {
	return b.newEvent(TypeIngestionJobCompleted, p)
}

// JobPartiallyFailed builds EVT-012.
func (b *Builder) JobPartiallyFailed(p JobPartiallyFailedPayload) (platformevents.Event, error) {
	return b.newEvent(TypeIngestionJobPartiallyFailed, p)
}

// JobFailed builds the terminal hard-failure event (ADR-0016). Emitted in the
// same transaction as the failed state change so a hard failure always produces a
// terminal event (no project status left hanging "running").
func (b *Builder) JobFailed(p JobFailedPayload) (platformevents.Event, error) {
	return b.newEvent(TypeIngestionJobFailed, p)
}

// StaleChunkPruned builds the CMD-014 event. It is written in the SAME transaction
// as the chunk deletions (ADR-0011, no dual write) so retention pruning and its
// notification commit atomically.
func (b *Builder) StaleChunkPruned(p StaleChunkPrunedPayload) (platformevents.Event, error) {
	return b.newEvent(TypeStaleChunkPruned, p)
}
