// Package jobpg holds the PostgreSQL adapters for the CTX-002 ingestion job
// store, snapshot store, connection resolver, and exclusion resolver.
//
// It is the infrastructure side of the ports defined in internal/ingestion/job:
// every state change is written together with its outbox events in one
// transaction (ADR-0011, no dual write), so a single worker emits a job's ordered
// event series atomically. The connection and exclusion resolvers read the shared
// repository_connections / project_exclusion_rules config rows READ-ONLY; they
// import no CTX-001 code and perform no cross-context join (NFR-007).
package jobpg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/adverax/codeatlas/internal/ingestion/job"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// Store is the pgx-backed implementation of job.Store, job.SnapshotStore,
// job.ConnectionResolver and job.ExclusionResolver over the shared pool.
type Store struct {
	pool *pgxpool.Pool
}

// New builds the store over the shared connection pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Compile-time assertions that Store satisfies the ingestion ports.
var (
	_ job.Store              = (*Store)(nil)
	_ job.SnapshotStore      = (*Store)(nil)
	_ job.ConnectionResolver = (*Store)(nil)
	_ job.ExclusionResolver  = (*Store)(nil)
)

const insertJobSQL = `
INSERT INTO ingestion_jobs
    (id, project_id, trigger_event_id, trigger_reason, repository_url, branch,
     status, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (trigger_event_id) DO NOTHING`

// CreateJob inserts a pending job. ON CONFLICT on the unique trigger_event_id
// makes consumption idempotent: a redelivered trigger inserts nothing and yields
// ErrDuplicateTrigger.
func (s *Store) CreateJob(ctx context.Context, j *job.IngestionJob) error {
	tag, err := s.pool.Exec(ctx, insertJobSQL,
		j.ID(), j.ProjectID(), j.TriggerEventID(), string(j.TriggerReason()),
		j.RepositoryURL(), j.Branch(), string(j.Status()), j.CreatedAt())
	if err != nil {
		return fmt.Errorf("jobpg: insert job: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return job.ErrDuplicateTrigger
	}
	return nil
}

const selectJobSQL = `
SELECT id, project_id, trigger_event_id, trigger_reason, repository_url, branch,
       commit_hash, status, COALESCE(snapshot_id::text, ''),
       files_indexed, files_skipped, files_failed,
       chunks_created, embeddings_created, embeddings_reused,
       created_at, started_at, completed_at
FROM ingestion_jobs WHERE id = $1`

// LoadJob rehydrates a job by id.
func (s *Store) LoadJob(ctx context.Context, jobID string) (*job.IngestionJob, error) {
	var (
		p          job.RehydrateParams
		reason     string
		status     string
		startedAt  *time.Time
		finishedAt *time.Time
	)
	row := s.pool.QueryRow(ctx, selectJobSQL, jobID)
	err := row.Scan(
		&p.ID, &p.ProjectID, &p.TriggerEventID, &reason, &p.RepositoryURL, &p.Branch,
		&p.CommitHash, &status, &p.SnapshotID,
		&p.Counts.FilesIndexed, &p.Counts.FilesSkipped, &p.Counts.FilesFailed,
		&p.Counts.ChunksCreated, &p.Counts.EmbeddingsCreated, &p.Counts.EmbeddingsReused,
		&p.CreatedAt, &startedAt, &finishedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, job.ErrJobNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("jobpg: load job: %w", err)
	}
	p.TriggerReason = job.TriggerReason(reason)
	p.Status = job.Status(status)
	p.TokenRef = "repository_connections/" + p.ProjectID
	if startedAt != nil {
		p.StartedAt = *startedAt
	}
	if finishedAt != nil {
		p.CompletedAt = *finishedAt
	}
	j := job.Rehydrate(p)
	return &j, nil
}

// StartJob persists the running transition and writes the JobStarted event in the
// SAME transaction (ADR-0011) — but EXACTLY ONCE, only on a real pending→running
// transition. The UPDATE is guarded on status='pending', so the JobStarted event
// (and the started-metric increment the orchestrator gates on the returned flag)
// is emitted once across the whole lifecycle even on the crash-recovery path.
//
// It returns (started, err):
//   - started=true: a pending row was moved to running and the event was written.
//   - started=false, err=nil: the job was already running — a janitor-reclaim
//     re-entry by the new owner. This is a RESUME: the original run already emitted
//     job_started and persisted its commit_hash, so we neither re-emit the event
//     nor overwrite commit_hash (keeping the DB row and the single job_started
//     payload consistent).
//   - err=job.ErrLostClaim: the job is already terminal (taken over by another
//     worker); no event is written and the orchestrator aborts.
func (s *Store) StartJob(ctx context.Context, j *job.IngestionJob, started platformevents.Event) (bool, error) {
	var fresh bool
	err := s.withinTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE ingestion_jobs SET status='running', commit_hash=$2, started_at=$3
			 WHERE id=$1 AND status='pending'`,
			j.ID(), j.CommitHash(), j.StartedAt())
		if err != nil {
			return fmt.Errorf("jobpg: update start: %w", err)
		}
		if tag.RowsAffected() == 1 {
			// Real pending→running transition: emit job_started exactly once.
			fresh = true
			return platformevents.Write(ctx, tx, started)
		}
		// No pending row matched: either a reclaim re-entry (already running) or a
		// terminal takeover by another worker. Inspect the current status to decide.
		var status string
		if err := tx.QueryRow(ctx,
			`SELECT status FROM ingestion_jobs WHERE id=$1`, j.ID()).Scan(&status); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return job.ErrJobNotFound
			}
			return fmt.Errorf("jobpg: check start status: %w", err)
		}
		if status == string(job.StatusRunning) {
			return nil // resume: job_started already emitted by the original run
		}
		return job.ErrLostClaim
	})
	if err != nil {
		return false, err
	}
	return fresh, nil
}

const insertOutcomeSQL = `
INSERT INTO ingestion_file_outcomes
    (job_id, file_path, outcome, language, parser, skip_reason, error_message,
     secret_type, chunk_count, content_hash, recorded_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (job_id, file_path) DO NOTHING`

// SaveOutcome persists one file outcome row and its events atomically. It is
// guarded twice against a lapsed-claim double-write: (1) the job must still be
// running — a terminal job means another worker took over, reported as
// job.ErrLostClaim (no outcome, no event); (2) the (job_id, file_path) UNIQUE
// constraint + ON CONFLICT DO NOTHING make a re-processed file a no-op so it can
// never double-record an outcome.
func (s *Store) SaveOutcome(ctx context.Context, jobID string, o job.FileOutcome, evts []platformevents.Event) error {
	return s.withinTx(ctx, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx,
			`SELECT status FROM ingestion_jobs WHERE id=$1 FOR UPDATE`, jobID).Scan(&status); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return job.ErrJobNotFound
			}
			return fmt.Errorf("jobpg: lock job for outcome: %w", err)
		}
		if status != string(job.StatusRunning) {
			return job.ErrLostClaim
		}
		tag, err := tx.Exec(ctx, insertOutcomeSQL,
			jobID, o.Path, string(o.Outcome), nullable(o.Language), nullable(o.Parser),
			nullable(o.SkipReason), nullable(o.ErrorMessage), nullable(o.SecretType),
			o.ChunkCount, nullable(o.ContentHash), o.RecordedAt)
		if err != nil {
			return fmt.Errorf("jobpg: insert outcome: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// File already recorded (re-processed): do not re-emit its events.
			return nil
		}
		for _, e := range evts {
			if err := platformevents.Write(ctx, tx, e); err != nil {
				return err
			}
		}
		return nil
	})
}

// CompleteJob persists the terminal transition and the completion event. The
// UPDATE is the single-writer gate: it fires only while the job is still running,
// so exactly one worker flips running→terminal and writes the completion event. A
// zero-row result (already terminated by another worker after a lapsed claim) is
// reported as job.ErrLostClaim and the event is not written.
func (s *Store) CompleteJob(ctx context.Context, j *job.IngestionJob, completion platformevents.Event) error {
	c := j.Counts()
	return s.withinTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
UPDATE ingestion_jobs
SET status=$2, snapshot_id=$3, files_indexed=$4, files_skipped=$5, files_failed=$6,
    chunks_created=$7, embeddings_created=$8, embeddings_reused=$9, completed_at=$10
WHERE id=$1 AND status='running'`,
			j.ID(), string(j.Status()), nullableUUID(j.SnapshotID()),
			c.FilesIndexed, c.FilesSkipped, c.FilesFailed,
			c.ChunksCreated, c.EmbeddingsCreated, c.EmbeddingsReused, j.CompletedAt())
		if err != nil {
			return fmt.Errorf("jobpg: update complete: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return job.ErrLostClaim
		}
		return platformevents.Write(ctx, tx, completion)
	})
}

// FailJob persists a hard-failed terminal transition (no snapshot) and writes the
// IngestionJobFailed event in the SAME transaction (ADR-0016) so a hard failure
// always yields a terminal event. The UPDATE is guarded on the non-terminal
// statuses; a zero-row result (already terminated by another worker) is reported
// as job.ErrLostClaim and the event is not written.
func (s *Store) FailJob(ctx context.Context, j *job.IngestionJob, failed platformevents.Event) error {
	return s.withinTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE ingestion_jobs SET status=$2, completed_at=$3
			 WHERE id=$1 AND status IN ('pending', 'running')`,
			j.ID(), string(j.Status()), j.CompletedAt())
		if err != nil {
			return fmt.Errorf("jobpg: update fail: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return job.ErrLostClaim
		}
		return platformevents.Write(ctx, tx, failed)
	})
}

// CreateSnapshot persists a snapshot row for a completed job (INV-005) and
// returns its id. The minimal snapshot model here is extended by the snapshot
// card (ADR-0018).
func (s *Store) CreateSnapshot(ctx context.Context, projectID, jobID, commitHash string) (string, error) {
	id := uuid.NewString()
	_, err := s.pool.Exec(ctx,
		`INSERT INTO ingestion_snapshots (id, project_id, job_id, commit_hash) VALUES ($1, $2, $3, $4)`,
		id, projectID, jobID, commitHash)
	if err != nil {
		return "", fmt.Errorf("jobpg: insert snapshot: %w", err)
	}
	return id, nil
}

// Resolve returns a project's repository coordinates from the shared connection
// row. The token_ref is derived (secret-free); the secret is resolved later via
// the platform credential seam.
func (s *Store) Resolve(ctx context.Context, projectID string) (job.Connection, error) {
	var repoURL, branch string
	err := s.pool.QueryRow(ctx,
		`SELECT repository_url, branch FROM repository_connections WHERE project_id = $1`,
		projectID).Scan(&repoURL, &branch)
	if errors.Is(err, pgx.ErrNoRows) {
		return job.Connection{}, fmt.Errorf("jobpg: no repository connection for project %s", projectID)
	}
	if err != nil {
		return job.Connection{}, fmt.Errorf("jobpg: resolve connection: %w", err)
	}
	return job.Connection{
		RepositoryURL: repoURL,
		Branch:        branch,
		TokenRef:      "repository_connections/" + projectID,
	}, nil
}

// Rules returns a project's exclusion patterns, or nil when none are configured
// (the detector then applies its defaults).
func (s *Store) Rules(ctx context.Context, projectID string) ([]string, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx,
		`SELECT patterns FROM project_exclusion_rules WHERE project_id = $1`,
		projectID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("jobpg: load exclusion rules: %w", err)
	}
	var patterns []string
	if err := json.Unmarshal(raw, &patterns); err != nil {
		return nil, fmt.Errorf("jobpg: decode exclusion rules: %w", err)
	}
	return patterns, nil
}

func (s *Store) withinTx(ctx context.Context, fn func(tx pgx.Tx) error) (err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("jobpg: begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("jobpg: commit tx: %w", err)
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableUUID(s string) any {
	if s == "" {
		return nil
	}
	return s
}
