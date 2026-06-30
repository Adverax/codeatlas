package job

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/adverax/codeatlas/internal/ingestion/clone"
	"github.com/adverax/codeatlas/internal/ingestion/detect"
	ingevents "github.com/adverax/codeatlas/internal/ingestion/events"
	"github.com/adverax/codeatlas/internal/ingestion/secret"
	"github.com/adverax/codeatlas/internal/observability/collector"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// defaultSnapshotRetention is the bounded number of snapshots kept per project when
// none is configured (ADR-0018: active snapshot + 2 prior).
const defaultSnapshotRetention = 3

// Orchestrator runs a single IngestionJob end to end (COMP-007): clone → detect →
// per-file ProcessFile (secret gate → chunk/embed) → complete. It owns the
// pipeline; all I/O is via the ports in ports.go. Per-file failures are isolated
// (FR-016): one file erroring — or panicking — never aborts the job.
type Orchestrator struct {
	store       Store
	cloner      Cloner
	credentials CredentialResolver
	exclusions  ExclusionResolver
	connections ConnectionResolver
	indexer     Indexer
	scanner     *secret.Scanner
	snapshots   SnapshotStore
	reindex     ReindexStore
	observer    Observer
	logger      *slog.Logger
	now         func() time.Time
	// fileConcurrency bounds how many of a single job's files are processed
	// concurrently (NFR-001 intra-job parallelism, ADR-0015). Always >= 1.
	fileConcurrency int
	// snapshotRetention is the bounded number of snapshots kept per project
	// (ADR-0018). Always >= 1 (the active snapshot is never pruned).
	snapshotRetention int
}

// Deps bundles the orchestrator's collaborators.
type Deps struct {
	Store       Store
	Cloner      Cloner
	Credentials CredentialResolver
	Exclusions  ExclusionResolver
	Connections ConnectionResolver
	Indexer     Indexer
	Scanner     *secret.Scanner
	Snapshots   SnapshotStore
	// Reindex is the OPTIONAL incremental-reindex + retention surface (FR-014,
	// CMD-014). A nil Reindex makes the orchestrator full-index every file with no
	// retention pruning (CARD-004/005 behaviour).
	Reindex  ReindexStore
	Observer Observer
	// Logger is used for best-effort housekeeping diagnostics (e.g. a non-fatal
	// retention-prune failure). A nil Logger defaults to slog.Default().
	Logger *slog.Logger
	// Now is injectable for deterministic tests; defaults to time.Now().UTC().
	Now func() time.Time
	// FileConcurrency bounds intra-job file parallelism (NFR-001, ADR-0015). A
	// value <= 0 defaults to 8 (ADR-0015 worker_concurrency default).
	FileConcurrency int
	// SnapshotRetention is the bounded number of snapshots kept per project
	// (ADR-0018). A value <= 0 defaults to 3 (active + 2 prior).
	SnapshotRetention int
}

// NewOrchestrator builds an orchestrator. A nil Scanner defaults to secret.New();
// a nil Now defaults to time.Now().UTC().
func NewOrchestrator(d Deps) *Orchestrator {
	if d.Scanner == nil {
		d.Scanner = secret.New()
	}
	if d.Now == nil {
		d.Now = func() time.Time { return time.Now().UTC() }
	}
	if d.FileConcurrency <= 0 {
		d.FileConcurrency = 8
	}
	if d.SnapshotRetention <= 0 {
		d.SnapshotRetention = defaultSnapshotRetention
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	return &Orchestrator{
		store:             d.Store,
		cloner:            d.Cloner,
		credentials:       d.Credentials,
		exclusions:        d.Exclusions,
		connections:       d.Connections,
		indexer:           d.Indexer,
		scanner:           d.Scanner,
		snapshots:         d.Snapshots,
		reindex:           d.Reindex,
		observer:          d.Observer,
		logger:            d.Logger,
		now:               d.Now,
		fileConcurrency:   d.FileConcurrency,
		snapshotRetention: d.SnapshotRetention,
	}
}

// Run executes the pipeline for jobID. A returned error is retryable (the worker
// nacks the job back to the queue); nil means the job reached a terminal state
// and the worker acks it. Per-file errors are NOT returned — they are recorded
// and the job continues (FR-016).
func (o *Orchestrator) Run(ctx context.Context, jobID string) error {
	j, err := o.store.LoadJob(ctx, jobID)
	if err != nil {
		return err
	}
	if j.Status().IsTerminal() {
		return nil // redelivered after completion: idempotent ack
	}

	// 1. Resolve repository coordinates + clone (clone failure is a hard fail).
	ws, conn, err := o.cloneWorkspace(ctx, j)
	if err != nil {
		return o.hardFail(ctx, j, err)
	}
	defer func() { _ = ws.Cleanup() }()

	// 2. Start the job at the resolved commit and emit JobStarted (EVT-006).
	builder := ingevents.NewBuilder(j.ID(), j.TriggerEventID())
	if err := j.Start(ws.CommitHash, o.now()); err != nil {
		return fmt.Errorf("orchestrator: start job: %w", err)
	}
	started, err := builder.JobStarted(ingevents.JobStartedPayload{
		JobID:         j.ID(),
		ProjectID:     j.ProjectID(),
		CommitHash:    ws.CommitHash,
		Branch:        conn.Branch,
		TriggerReason: string(j.TriggerReason()),
		StartedAt:     j.StartedAt(),
	})
	if err != nil {
		return err
	}
	freshStart, err := o.store.StartJob(ctx, j, started)
	if err != nil {
		// A lost claim (another worker advanced the job) aborts silently: no
		// retry, no further events. The DB row is the single-writer authority.
		if errors.Is(err, ErrLostClaim) {
			return nil
		}
		return fmt.Errorf("orchestrator: persist start: %w", err)
	}
	// Emit the started event/metric EXACTLY ONCE: on a janitor-reclaim re-entry of
	// an already-running job (freshStart=false) the original run already emitted it,
	// so re-incrementing here would break the single-ordered-series invariant.
	if freshStart {
		o.observer.IngestionJobStarted(ctx, j.ProjectID(), j.ID())
	}

	// 2b. Resolve the incremental-reindex baseline (FR-014, ADR-0005). When a prior
	// snapshot exists at the SAME commit, take the no-op fast path (AC-040, AC-082):
	// carry every chunk forward into the new snapshot — no walk, no chunking, zero
	// EXT-003 calls — and complete with files_indexed=0.
	baseline, err := o.loadBaseline(ctx, j, ws.CommitHash)
	if err != nil {
		return o.hardFail(ctx, j, err)
	}
	if baseline.sameCommit {
		if _, lerr := o.reindex.CarryForwardAll(ctx, j.ID(), baseline.prevJobID); lerr != nil {
			return fmt.Errorf("orchestrator: carry-forward all: %w", lerr)
		}
		// Copy the prior job's indexed file-outcome rows to this job (NO events) so the
		// fast-path snapshot keeps a COMPLETE per-file baseline (FR-014). Without it the
		// snapshot is outcome-less: PreviousSnapshot's EXISTS-outcomes guard would skip
		// it and retention could age out the last real baseline (ADR-0018).
		if _, lerr := o.reindex.CopyFileOutcomes(ctx, j.ID(), baseline.prevJobID); lerr != nil {
			return fmt.Errorf("orchestrator: copy file outcomes: %w", lerr)
		}
		return o.complete(ctx, j, builder)
	}

	// 3. Detect structure + apply exclusions.
	rules, err := o.exclusions.Rules(ctx, j.ProjectID())
	if err != nil {
		return o.hardFail(ctx, j, fmt.Errorf("resolve exclusions: %w", err))
	}
	res, err := detect.New(rules).Walk(ws.Dir)
	if err != nil {
		return o.hardFail(ctx, j, fmt.Errorf("walk workspace: %w", err))
	}

	// 4. Emit FileSkipped for each excluded/binary/empty/generated file.
	for _, s := range res.Skipped {
		if err := o.recordSkip(ctx, j, builder, s.Path, s.Reason); err != nil {
			if errors.Is(err, ErrLostClaim) {
				return nil
			}
			return err
		}
	}

	// 5. ProcessFile per candidate concurrently under a bounded worker-group
	// (NFR-001 intra-job parallelism, ADR-0015). The chunk→embed→store work of
	// distinct files overlaps up to fileConcurrency; the aggregate mutation + the
	// per-file outcome persist for each file is serialised by mu so the in-memory
	// IngestionJob stays single-writer-consistent and the DB outcome writes do not
	// race. Per-file failures remain isolated (FR-016): processFile records them and
	// returns nil — only an infrastructure/persistence error (or ErrLostClaim)
	// propagates, which cancels the group so siblings stop promptly.
	var mu sync.Mutex
	grp, gctx := errgroup.WithContext(ctx)
	grp.SetLimit(o.fileConcurrency)
	for _, c := range res.Candidates {
		c := c
		grp.Go(func() error {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			return o.processFile(gctx, &mu, j, builder, c, baseline)
		})
	}
	if err := grp.Wait(); err != nil {
		// A lost claim aborts silently (another worker advanced the job); any other
		// error is an infrastructure failure the worker retries via nack.
		if errors.Is(err, ErrLostClaim) {
			return nil
		}
		return err
	}

	// 6. Create the snapshot and complete (INV-005).
	return o.complete(ctx, j, builder)
}

func (o *Orchestrator) cloneWorkspace(ctx context.Context, j *IngestionJob) (clone.Workspace, Connection, error) {
	conn := Connection{RepositoryURL: j.RepositoryURL(), Branch: j.Branch(), TokenRef: j.TokenRef()}
	if conn.RepositoryURL == "" && o.connections != nil {
		resolved, err := o.connections.Resolve(ctx, j.ProjectID())
		if err != nil {
			return clone.Workspace{}, conn, fmt.Errorf("resolve connection: %w", err)
		}
		conn = resolved
	}
	token, err := o.credentials.Resolve(ctx, conn.TokenRef)
	if err != nil {
		return clone.Workspace{}, conn, fmt.Errorf("resolve credential: %w", err)
	}
	ws, err := o.cloner.Clone(ctx, clone.Spec{
		RepositoryURL: conn.RepositoryURL,
		Branch:        conn.Branch,
		Token:         token,
		// CommitHash is the trigger's target commit when known: it makes the optional
		// clone cache commit-exact so a reindex never reuses a stale checkout (FR-014).
		// "" (unknown) safely disables the cache lookup for this clone.
		CommitHash: j.CommitHash(),
	})
	if err != nil {
		return clone.Workspace{}, conn, fmt.Errorf("clone: %w", err)
	}
	return ws, conn, nil
}

// processFile runs the secret gate then the chunk/embed stage for one candidate,
// recovering panics so a single bad file cannot crash the worker (FR-016). The
// secret scan runs PRE-chunk: a hit excludes the whole file before any Indexer
// call, so no secret value can reach a chunk or an external embedding call
// (INV-008, NFR-005, POL-003).
// mu serialises the aggregate mutation + per-file outcome persistence so that,
// although files are processed concurrently, the shared IngestionJob and the
// outcome writes are touched by one goroutine at a time (single-writer). The
// expensive chunk→embed→store work in indexer.Index runs OUTSIDE the lock so
// files genuinely overlap.
func (o *Orchestrator) processFile(ctx context.Context, mu *sync.Mutex, j *IngestionJob, b *ingevents.Builder, c detect.Candidate, baseline reindexBaseline) (err error) {
	defer func() {
		if r := recover(); r != nil {
			// A panic in one file is isolated and recorded as a failure.
			err = o.locked(mu, func() error {
				return o.recordFailure(ctx, j, b, c.Path, "panic", fmt.Sprintf("panic: %v", r))
			})
		}
	}()

	// Always-skip-by-path check first (covers unreadable .env/cert files).
	if finding, hit := o.scanner.ScanPath(c.Path); hit {
		return o.locked(mu, func() error { return o.recordSecret(ctx, j, b, c.Path, finding) })
	}

	content, readErr := os.ReadFile(c.AbsPath)
	if readErr != nil {
		return o.locked(mu, func() error { return o.recordFailure(ctx, j, b, c.Path, "read", readErr.Error()) })
	}

	// Incremental reindex (FR-014, ADR-0005): a file whose content hashes to the
	// same value the previous snapshot recorded is UNCHANGED. Carry its existing
	// chunks forward into the new snapshot without re-chunking or re-embedding
	// (NFR-006: zero EXT-003 calls, zero new chunk rows) and emit NO FileIndexed —
	// only genuinely (re)processed files are reported (AC-039). Deleted files are
	// never carried forward, so they drop out of the new snapshot (AC-041).
	hash := FileContentHash(content)
	if baseline.unchanged(c.Path, hash) {
		if o.reindex != nil {
			carried, lerr := o.reindex.CarryForwardFile(ctx, j.ID(), baseline.prevJobID, c.Path)
			if lerr != nil {
				return fmt.Errorf("orchestrator: carry-forward %q: %w", c.Path, lerr)
			}
			// Persist a carried-forward outcome row (outcome=indexed, prior hash, carried
			// chunk count) with NO FileIndexed event (AC-039: only genuinely changed/added
			// files emit FileIndexed). This keeps the new job's per-file baseline COMPLETE
			// so the NEXT incremental reindex still recognises this file as unchanged
			// (FR-014); without it a second consecutive reindex would re-read/re-chunk it.
			return o.locked(mu, func() error { return o.recordCarried(ctx, j, c, hash, carried) })
		}
		return nil
	}

	// Secret pre-chunk gate.
	if finding, hit := o.scanner.Scan(c.Path, content); hit {
		return o.locked(mu, func() error { return o.recordSecret(ctx, j, b, c.Path, finding) })
	}

	// Chunk + embed (CARD-005). Reached ONLY for secret-free files. This is the
	// parallel hot path — no lock is held here.
	result, idxErr := o.indexer.Index(ctx, IndexRequest{
		ProjectID: j.ProjectID(),
		JobID:     j.ID(),
		Path:      c.Path,
		Language:  c.Language,
		Content:   content,
	})
	if idxErr != nil {
		return o.locked(mu, func() error { return o.recordFailure(ctx, j, b, c.Path, parserOf(idxErr), idxErr.Error()) })
	}

	return o.locked(mu, func() error { return o.recordIndexed(ctx, j, b, c, result) })
}

// locked runs fn while holding mu, serialising aggregate mutation + persistence
// across the concurrent per-file goroutines.
func (o *Orchestrator) locked(mu *sync.Mutex, fn func() error) error {
	mu.Lock()
	defer mu.Unlock()
	return fn()
}

func (o *Orchestrator) recordIndexed(ctx context.Context, j *IngestionJob, b *ingevents.Builder, c detect.Candidate, r IndexResult) error {
	outcome := FileOutcome{
		Path:        c.Path,
		Outcome:     OutcomeIndexed,
		Language:    c.Language,
		ChunkCount:  r.ChunkCount,
		ContentHash: r.ContentHash,
		RecordedAt:  o.now(),
	}
	if err := j.RecordIndexed(outcome); err != nil {
		return err
	}
	if err := j.AddEmbeddingCounts(r.EmbeddingsCreated, r.EmbeddingsReused); err != nil {
		return err
	}
	evt, err := b.FileIndexed(ingevents.FileIndexedPayload{
		JobID:           j.ID(),
		FilePath:        c.Path,
		Language:        c.Language,
		ChunkCount:      r.ChunkCount,
		EmbeddingReused: r.EmbeddingsReused > 0,
		ContentHash:     r.ContentHash,
		IndexedAt:       outcome.RecordedAt,
	})
	if err != nil {
		return err
	}
	if err := o.store.SaveOutcome(ctx, j.ID(), outcome, []platformevents.Event{evt}); err != nil {
		return err
	}
	o.observer.FileIndexed(ctx, j.ProjectID(), c.Path)
	return nil
}

// recordCarried persists the per-file outcome row for an UNCHANGED file carried
// forward by an incremental reindex (FR-014): outcome=indexed with the prior content
// hash and the carried chunk count, and NO events. The file's existing chunks were
// already linked to the new job by CarryForwardFile; this writes only the baseline row
// the NEXT reindex needs to recognise the file as unchanged. It deliberately emits NO
// FileIndexed event (AC-039) and does NOT increment files_indexed — the file was not
// (re)processed, only relinked.
func (o *Orchestrator) recordCarried(ctx context.Context, j *IngestionJob, c detect.Candidate, contentHash string, chunkCount int) error {
	outcome := FileOutcome{
		Path:        c.Path,
		Outcome:     OutcomeIndexed,
		Language:    c.Language,
		ChunkCount:  chunkCount,
		ContentHash: contentHash,
		RecordedAt:  o.now(),
	}
	return o.store.SaveOutcome(ctx, j.ID(), outcome, nil)
}

func (o *Orchestrator) recordSkip(ctx context.Context, j *IngestionJob, b *ingevents.Builder, path, reason string) error {
	outcome := FileOutcome{Path: path, Outcome: OutcomeSkipped, SkipReason: reason, RecordedAt: o.now()}
	if err := j.RecordSkipped(outcome); err != nil {
		return err
	}
	evt, err := b.FileSkipped(ingevents.FileSkippedPayload{
		JobID:      j.ID(),
		FilePath:   path,
		SkipReason: reason,
		SkippedAt:  outcome.RecordedAt,
	})
	if err != nil {
		return err
	}
	if err := o.store.SaveOutcome(ctx, j.ID(), outcome, []platformevents.Event{evt}); err != nil {
		return err
	}
	o.observer.FileSkipped(ctx, j.ProjectID(), path, reason)
	return nil
}

// recordSecret emits SecretDetected (EVT-010, no value) + FileSkipped
// (reason=secret_detected, EVT-008) in one transaction and skips the file
// (POL-003). The Indexer is never called for this file.
func (o *Orchestrator) recordSecret(ctx context.Context, j *IngestionJob, b *ingevents.Builder, path string, f secret.Finding) error {
	now := o.now()
	outcome := FileOutcome{
		Path:       path,
		Outcome:    OutcomeSkipped,
		SkipReason: "secret_detected",
		SecretType: string(f.Type),
		RecordedAt: now,
	}
	if err := j.RecordSkipped(outcome); err != nil {
		return err
	}
	detected, err := b.SecretDetected(ingevents.SecretDetectedPayload{
		JobID:      j.ID(),
		FilePath:   path,
		SecretType: string(f.Type),
		DetectedAt: now,
	})
	if err != nil {
		return err
	}
	skipped, err := b.FileSkipped(ingevents.FileSkippedPayload{
		JobID:      j.ID(),
		FilePath:   path,
		SkipReason: "secret_detected",
		SkippedAt:  now,
	})
	if err != nil {
		return err
	}
	if err := o.store.SaveOutcome(ctx, j.ID(), outcome, []platformevents.Event{detected, skipped}); err != nil {
		return err
	}
	o.observer.FileSkipped(ctx, j.ProjectID(), path, "secret_detected")
	return nil
}

func (o *Orchestrator) recordFailure(ctx context.Context, j *IngestionJob, b *ingevents.Builder, path, parser, msg string) error {
	now := o.now()
	outcome := FileOutcome{
		Path:         path,
		Outcome:      OutcomeFailed,
		Parser:       parser,
		ErrorMessage: msg,
		RecordedAt:   now,
	}
	if err := j.RecordFailed(outcome); err != nil {
		return err
	}
	evt, err := b.FileFailed(ingevents.FileFailedPayload{
		JobID:        j.ID(),
		FilePath:     path,
		Parser:       parser,
		ErrorMessage: msg,
		FailedAt:     now,
	})
	if err != nil {
		return err
	}
	if err := o.store.SaveOutcome(ctx, j.ID(), outcome, []platformevents.Event{evt}); err != nil {
		return err
	}
	o.observer.FileFailed(ctx, j.ProjectID(), path, msg)
	return nil
}

func (o *Orchestrator) complete(ctx context.Context, j *IngestionJob, b *ingevents.Builder) error {
	snapshotID, err := o.snapshots.CreateSnapshot(ctx, j.ProjectID(), j.ID(), j.CommitHash())
	if err != nil {
		return o.hardFail(ctx, j, fmt.Errorf("create snapshot: %w", err))
	}
	status, err := j.Complete(snapshotID, o.now())
	if err != nil {
		return fmt.Errorf("orchestrator: complete: %w", err)
	}
	counts := j.Counts()

	var completion platformevents.Event
	if status == StatusPartiallyFailed {
		completion, err = b.JobPartiallyFailed(ingevents.JobPartiallyFailedPayload{
			JobID:             j.ID(),
			ProjectID:         j.ProjectID(),
			SnapshotID:        snapshotID,
			FilesIndexed:      counts.FilesIndexed,
			FilesSkipped:      counts.FilesSkipped,
			FilesFailed:       counts.FilesFailed,
			FailedFileRecords: failedRecords(j),
			CompletedAt:       j.CompletedAt(),
		})
	} else {
		completion, err = b.JobCompleted(ingevents.JobCompletedPayload{
			JobID:             j.ID(),
			ProjectID:         j.ProjectID(),
			SnapshotID:        snapshotID,
			FilesIndexed:      counts.FilesIndexed,
			FilesSkipped:      counts.FilesSkipped,
			FilesFailed:       counts.FilesFailed,
			ChunksCreated:     counts.ChunksCreated,
			EmbeddingsCreated: counts.EmbeddingsCreated,
			EmbeddingsReused:  counts.EmbeddingsReused,
			CompletedAt:       j.CompletedAt(),
		})
	}
	if err != nil {
		return err
	}
	if err := o.store.CompleteJob(ctx, j, completion); err != nil {
		if errors.Is(err, ErrLostClaim) {
			return nil // another worker already terminated this job
		}
		return fmt.Errorf("orchestrator: persist completion: %w", err)
	}

	result := collector.IngestionResult{
		JobID:             j.ID(),
		FilesIndexed:      counts.FilesIndexed,
		FilesSkipped:      counts.FilesSkipped,
		FilesFailed:       counts.FilesFailed,
		ChunksCreated:     counts.ChunksCreated,
		EmbeddingsCreated: counts.EmbeddingsCreated,
		EmbeddingsReused:  counts.EmbeddingsReused,
		Duration:          j.CompletedAt().Sub(j.StartedAt()),
	}
	if status == StatusPartiallyFailed {
		o.observer.IngestionJobPartiallyFailed(ctx, j.ProjectID(), result)
	} else {
		o.observer.IngestionJobCompleted(ctx, j.ProjectID(), result)
	}

	// Enforce bounded N-snapshot retention (ADR-0018, CMD-014) AFTER the job is
	// durably complete. Best-effort: a prune failure must not fail (and re-run) the
	// job — see pruneStaleChunks.
	o.pruneStaleChunks(ctx, j, snapshotID)
	return nil
}

// loadBaseline resolves the incremental-reindex baseline from the project's
// previous snapshot (FR-014). A nil ReindexStore, or a project with no prior
// snapshot, yields a zero baseline that makes every file a full index.
func (o *Orchestrator) loadBaseline(ctx context.Context, j *IngestionJob, commit string) (reindexBaseline, error) {
	if o.reindex == nil {
		return reindexBaseline{}, nil
	}
	prev, ok, err := o.reindex.PreviousSnapshot(ctx, j.ProjectID(), j.ID())
	if err != nil {
		return reindexBaseline{}, fmt.Errorf("load previous snapshot: %w", err)
	}
	if !ok {
		return reindexBaseline{}, nil // first index for this project
	}
	if prev.CommitHash != "" && prev.CommitHash == commit {
		return reindexBaseline{prevJobID: prev.JobID, sameCommit: true}, nil
	}
	hashes, err := o.reindex.PriorFileHashes(ctx, prev.JobID)
	if err != nil {
		return reindexBaseline{}, fmt.Errorf("load prior file hashes: %w", err)
	}
	return reindexBaseline{prevJobID: prev.JobID, hashes: hashes}, nil
}

// pruneStaleChunks runs the retention prune for the just-completed reindex. It is
// best-effort: the new snapshot is already committed, so a prune error is logged
// and left for the next reindex (the prune is idempotent) rather than failing the
// job, which would otherwise re-run the entire pipeline.
func (o *Orchestrator) pruneStaleChunks(ctx context.Context, j *IngestionJob, newSnapshotID string) {
	if o.reindex == nil {
		return
	}
	stats, err := o.reindex.PruneStaleChunks(ctx, PruneParams{
		ProjectID:      j.ProjectID(),
		JobID:          j.ID(),
		NewSnapshotID:  newSnapshotID,
		TriggerEventID: j.TriggerEventID(),
		Keep:           o.snapshotRetention,
	})
	if err != nil {
		o.logger.WarnContext(ctx, "stale-chunk prune failed",
			slog.String("project_id", j.ProjectID()),
			slog.String("job_id", j.ID()),
			slog.Any("error", err))
		return
	}
	if stats.PrunedSnapshots > 0 || stats.PrunedChunks > 0 {
		o.observer.StaleChunkPruned(ctx, j.ProjectID(), stats.PrunedSnapshots, stats.PrunedChunks)
	}
}

// reindexBaseline is the incremental-reindex baseline (FR-014, ADR-0005) derived
// from a project's previous snapshot. The zero value (no prior snapshot) makes
// every file a full index.
type reindexBaseline struct {
	prevJobID  string
	sameCommit bool
	hashes     map[string]string // file_path -> prior file content_hash (indexed files)
}

// unchanged reports whether path's fresh content hash matches the prior snapshot's
// recorded hash for that file (i.e. the file is byte-identical and can be carried
// forward without re-embedding).
func (b reindexBaseline) unchanged(path, hash string) bool {
	if b.hashes == nil {
		return false
	}
	h, ok := b.hashes[path]
	return ok && h == hash
}

// FileContentHash is the file-level content hash used for the incremental delta. It
// MUST stay byte-for-byte identical to internal/ingestion/index.fileHash — the hash
// recorded on the per-file outcome row by the indexer (SHA-256 of the raw file
// bytes) — or an unchanged file would not be detected and every file would re-chunk.
// That coupling is pinned by the equivalence test in the index package
// (TestFileHash_MatchesOrchestrator). It is exported solely so that test can compare
// the two implementations across the package boundary.
func FileContentHash(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// hardFail terminates a job that could not run at all (e.g. clone failed). The
// failure is durable so the queue does not retry forever; AC-045 (all files
// fail) is handled by the per-file path + Complete → partially_failed instead.
// It emits a terminal IngestionJobFailed event (ADR-0016) in the SAME transaction
// as the state change so a hard failure never leaves a subscriber (project
// status) hanging "running".
func (o *Orchestrator) hardFail(ctx context.Context, j *IngestionJob, cause error) error {
	if ferr := j.Fail(o.now()); ferr != nil {
		return fmt.Errorf("orchestrator: fail job: %w (cause: %v)", ferr, cause)
	}
	failed, berr := ingevents.NewBuilder(j.ID(), j.TriggerEventID()).JobFailed(ingevents.JobFailedPayload{
		JobID:         j.ID(),
		ProjectID:     j.ProjectID(),
		TriggerReason: string(j.TriggerReason()),
		ErrorMessage:  cause.Error(),
		FailedAt:      j.CompletedAt(),
	})
	if berr != nil {
		return fmt.Errorf("orchestrator: build job-failed event: %w (cause: %v)", berr, cause)
	}
	if perr := o.store.FailJob(ctx, j, failed); perr != nil {
		if errors.Is(perr, ErrLostClaim) {
			return nil // another worker already terminated this job
		}
		return fmt.Errorf("orchestrator: persist failure: %w (cause: %v)", perr, cause)
	}
	o.observer.IngestionJobFailed(ctx, j.ProjectID(), j.ID(), cause.Error())
	return nil
}

func failedRecords(j *IngestionJob) []ingevents.FailedFileRecord {
	var out []ingevents.FailedFileRecord
	for _, o := range j.FailedOutcomes() {
		out = append(out, ingevents.FailedFileRecord{
			FilePath:     o.Path,
			Parser:       o.Parser,
			ErrorMessage: o.ErrorMessage,
			FailedAt:     o.RecordedAt,
		})
	}
	return out
}
