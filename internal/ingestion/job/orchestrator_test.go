package job_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/adverax/codeatlas/internal/ingestion/clone"
	ingevents "github.com/adverax/codeatlas/internal/ingestion/events"
	"github.com/adverax/codeatlas/internal/ingestion/job"
	"github.com/adverax/codeatlas/internal/observability/collector"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// TestIngestion_CompletedJobHasSnapshotID covers AC-088: a fully-indexed job
// completes with a non-null snapshot id referencing a persisted snapshot.
func TestIngestion_CompletedJobHasSnapshotID(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{"main.go": "package main\nfunc main() {}\n"}}
	orch := newOrchestrator(store, cloner, job.NopIndexer{})

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}
	completed := store.eventsOfType(ingevents.TypeIngestionJobCompleted)
	if len(completed) != 1 {
		t.Fatalf("IngestionJobCompleted events = %d, want 1", len(completed))
	}
	var p ingevents.JobCompletedPayload
	mustUnmarshal(t, completed[0].Payload, &p)
	if p.SnapshotID == "" {
		t.Error("completed event has empty snapshot_id (INV-005)")
	}
	if len(store.snapshots) != 1 {
		t.Errorf("persisted snapshots = %d, want 1", len(store.snapshots))
	}
}

// TestIngestion_HardFailEmitsJobFailedEvent: a clone failure (a hard failure
// before any file is processed) must emit a terminal IngestionJobFailed event in
// the same unit of work as the failed transition (ADR-0016) so a subscriber
// (project status) is never left hanging "running".
func TestIngestion_HardFailEmitsJobFailedEvent(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{err: fmt.Errorf("clone: repository unreachable")}
	orch := newOrchestrator(store, cloner, job.NopIndexer{})

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err) // a hard failure is terminal, not a retryable error
	}

	failed := store.eventsOfType(ingevents.TypeIngestionJobFailed)
	if len(failed) != 1 {
		t.Fatalf("IngestionJobFailed events = %d, want 1", len(failed))
	}
	var p ingevents.JobFailedPayload
	mustUnmarshal(t, failed[0].Payload, &p)
	if p.JobID != "job-1" || p.ProjectID != "p1" || p.ErrorMessage == "" {
		t.Errorf("JobFailed payload = %+v, want job-1/p1 with error set", p)
	}
	// No JobStarted/Completed events: the job never ran.
	if got := len(store.eventsOfType(ingevents.TypeIngestionJobStarted)); got != 0 {
		t.Errorf("JobStarted events = %d, want 0 (clone failed before start)", got)
	}
}

// lostClaimStore wraps memStore and forces a chosen state-transition to report a
// lost claim (the DB optimistic guard affecting zero rows), simulating a
// lapsed-claim takeover by another worker.
type lostClaimStore struct {
	*memStore
	failStart    bool
	failComplete bool
}

func (l *lostClaimStore) StartJob(ctx context.Context, j *job.IngestionJob, e platformevents.Event) (bool, error) {
	if l.failStart {
		return false, job.ErrLostClaim
	}
	return l.memStore.StartJob(ctx, j, e)
}

func (l *lostClaimStore) CompleteJob(ctx context.Context, j *job.IngestionJob, e platformevents.Event) error {
	if l.failComplete {
		return job.ErrLostClaim
	}
	return l.memStore.CompleteJob(ctx, j, e)
}

func newOrchestratorWithStore(store job.Store, mem *memStore, cloner clone.Cloner, indexer job.Indexer) *job.Orchestrator {
	return job.NewOrchestrator(job.Deps{
		Store:       store,
		Cloner:      cloner,
		Credentials: staticCreds{},
		Exclusions:  mem,
		Connections: mem,
		Indexer:     indexer,
		Snapshots:   mem,
		Observer:    nopObserver{},
	})
}

// TestIngestion_LostClaimOnStartAbortsSilently: when StartJob reports ErrLostClaim
// (another worker advanced the job after a lapsed-claim re-queue), the
// orchestrator aborts WITHOUT error and WITHOUT emitting any event — the DB row is
// the single-writer authority, so this worker never double-writes a job's event
// series.
func TestIngestion_LostClaimOnStartAbortsSilently(t *testing.T) {
	mem := newMemStore()
	id := seedJob(mem, "job-1", "p1", "trig-1")
	store := &lostClaimStore{memStore: mem, failStart: true}
	cloner := &fakeCloner{files: map[string]string{"main.go": "package main\n"}}
	orch := newOrchestratorWithStore(store, mem, cloner, job.NopIndexer{})

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run = %v, want nil (lost claim aborts silently, no retry)", err)
	}
	if got := len(mem.allEvents()); got != 0 {
		t.Errorf("emitted %d events after lost claim, want 0", got)
	}
}

// TestIngestion_LostClaimOnCompleteAbortsSilently: a worker that loses the claim at
// the terminal CompleteJob step (another worker already terminated the job) must
// not emit a duplicate completion event.
func TestIngestion_LostClaimOnCompleteAbortsSilently(t *testing.T) {
	mem := newMemStore()
	id := seedJob(mem, "job-1", "p1", "trig-1")
	store := &lostClaimStore{memStore: mem, failComplete: true}
	cloner := &fakeCloner{files: map[string]string{"main.go": "package main\n"}}
	orch := newOrchestratorWithStore(store, mem, cloner, job.NopIndexer{})

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run = %v, want nil (lost claim at completion aborts silently)", err)
	}
	if got := len(mem.eventsOfType(ingevents.TypeIngestionJobCompleted)); got != 0 {
		t.Errorf("JobCompleted events = %d, want 0 (claim lost at completion)", got)
	}
}

// TestIngestion_ReclaimedRunningJobEmitsExactlyOneJobStarted is the crash-recovery
// re-entry regression (F-001): after a janitor reclaim the new owner re-runs the
// pipeline against an already-'running' job. j.Start() is a no-op on a running job
// and StartJob must treat the re-entry as a RESUME — so across the WHOLE lifecycle
// exactly one ingestion.job_started event is emitted (no duplicate on the primary
// recovery path), and the started observer fires only on the fresh start.
func TestIngestion_ReclaimedRunningJobEmitsExactlyOneJobStarted(t *testing.T) {
	mem := newMemStore()
	id := seedJob(mem, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{"main.go": "package main\n"}}
	obs := &countingObserver{}
	orch := job.NewOrchestrator(job.Deps{
		Store:       mem,
		Cloner:      cloner,
		Credentials: staticCreds{},
		Exclusions:  mem,
		Connections: mem,
		Indexer:     job.NopIndexer{},
		Snapshots:   mem,
		Observer:    obs,
	})

	// Run #1: a fresh pending job — emits job_started once, then we simulate a
	// crash by leaving the job 'running' (re-seed it to running for run #2 the way
	// a janitor reclaim would: the row is running, job_started already emitted).
	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run #1: %v", err)
	}

	// Reset the in-memory job to 'running' (as a reclaim leaves it) WITHOUT clearing
	// startedJobs — modelling: the original run persisted running + emitted
	// job_started, then the worker crashed before completing.
	mem.mu.Lock()
	rehydrated := job.Rehydrate(job.RehydrateParams{
		ID: "job-1", ProjectID: "p1", TriggerEventID: "trig-1",
		TriggerReason: job.TriggerRepositoryConnected,
		RepositoryURL: "https://example.com/p1.git",
		CommitHash:    "deadbeefcafe", Status: job.StatusRunning,
	})
	mem.jobs["job-1"] = &rehydrated
	mem.mu.Unlock()

	// Run #2: the reclaim re-entry. StartJob sees an already-started job → RESUME.
	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run #2 (reclaim re-entry): %v", err)
	}

	if got := len(mem.eventsOfType(ingevents.TypeIngestionJobStarted)); got != 1 {
		t.Errorf("job_started events across lifecycle = %d, want exactly 1", got)
	}
	if obs.started != 1 {
		t.Errorf("IngestionJobStarted observer fired %d times, want 1 (resume must not re-increment)", obs.started)
	}
}

// countingObserver counts IngestionJobStarted/Failed calls for assertions.
type countingObserver struct {
	started int
	failed  int
}

func (o *countingObserver) IngestionJobStarted(context.Context, string, string) { o.started++ }
func (o *countingObserver) FileIndexed(context.Context, string, string)         {}
func (o *countingObserver) FileSkipped(context.Context, string, string, string) {}
func (o *countingObserver) FileFailed(context.Context, string, string, string)  {}
func (o *countingObserver) IngestionJobFailed(context.Context, string, string, string) {
	o.failed++
}
func (o *countingObserver) IngestionJobCompleted(context.Context, string, collector.IngestionResult) {
}
func (o *countingObserver) IngestionJobPartiallyFailed(context.Context, string, collector.IngestionResult) {
}
func (o *countingObserver) StaleChunkPruned(context.Context, string, int, int) {}

// TestIngestion_HardFailUsesJobFailedObserver (F-005): a hard failure (clone
// failed) records the dedicated IngestionJobFailed observer metric, NOT the
// per-file FileFailed metric with an empty path.
func TestIngestion_HardFailUsesJobFailedObserver(t *testing.T) {
	mem := newMemStore()
	id := seedJob(mem, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{err: fmt.Errorf("clone: repository unreachable")}
	obs := &countingObserver{}
	orch := job.NewOrchestrator(job.Deps{
		Store:       mem,
		Cloner:      cloner,
		Credentials: staticCreds{},
		Exclusions:  mem,
		Connections: mem,
		Indexer:     job.NopIndexer{},
		Snapshots:   mem,
		Observer:    obs,
	})

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if obs.failed != 1 {
		t.Errorf("IngestionJobFailed observer fired %d times, want 1", obs.failed)
	}
}

// TestIngestion_FailedFileLoggedAndPipelineContinues covers AC-046: a file that
// fails to parse emits FileFailed (parser=go_ast) and the job continues.
func TestIngestion_FailedFileLoggedAndPipelineContinues(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{
		"good.go": "package main\n",
		"bad.go":  "package main\n",
	}}
	indexer := &scriptIndexer{fail: func(path string) error {
		if path == "bad.go" {
			return &job.IndexError{Parser: "go_ast", Err: fmt.Errorf("invalid syntax")}
		}
		return nil
	}}
	orch := newOrchestrator(store, cloner, indexer)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}

	failed := store.eventsOfType(ingevents.TypeFileFailed)
	if len(failed) != 1 {
		t.Fatalf("FileFailed events = %d, want 1", len(failed))
	}
	var fp ingevents.FileFailedPayload
	mustUnmarshal(t, failed[0].Payload, &fp)
	if fp.FilePath != "bad.go" || fp.Parser != "go_ast" || fp.ErrorMessage == "" {
		t.Errorf("FileFailed payload = %+v, want path=bad.go parser=go_ast error set", fp)
	}
	// The good file still got indexed: pipeline continued past the failure.
	if got := len(store.eventsOfType(ingevents.TypeFileIndexed)); got != 1 {
		t.Errorf("FileIndexed events = %d, want 1 (pipeline must continue)", got)
	}
}

// TestIngestion_AllFilesFailedProducesPartiallyFailed covers AC-047.
func TestIngestion_AllFilesFailedProducesPartiallyFailed(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	files := map[string]string{}
	for i := 0; i < 5; i++ {
		files[fmt.Sprintf("f%d.go", i)] = "package main\n"
	}
	cloner := &fakeCloner{files: files}
	indexer := &scriptIndexer{fail: func(string) error {
		return &job.IndexError{Parser: "go_ast", Err: fmt.Errorf("parse error")}
	}}
	orch := newOrchestrator(store, cloner, indexer)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := len(store.eventsOfType(ingevents.TypeIngestionJobCompleted)); got != 0 {
		t.Errorf("got %d JobCompleted events, want 0 (must be partially failed)", got)
	}
	pf := store.eventsOfType(ingevents.TypeIngestionJobPartiallyFailed)
	if len(pf) != 1 {
		t.Fatalf("IngestionJobPartiallyFailed events = %d, want 1", len(pf))
	}
	var p ingevents.JobPartiallyFailedPayload
	mustUnmarshal(t, pf[0].Payload, &p)
	if p.FilesFailed != 5 || len(p.FailedFileRecords) != 5 {
		t.Errorf("FilesFailed=%d records=%d, want 5/5", p.FilesFailed, len(p.FailedFileRecords))
	}
}

// TestIngestion_FailedEmbeddingRecordedWithCorrectParser covers AC-048.
func TestIngestion_FailedEmbeddingRecordedWithCorrectParser(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{"a.go": "package main\n"}}
	indexer := &scriptIndexer{fail: func(string) error {
		return &job.IndexError{Parser: "embedding", Err: fmt.Errorf("provider 500")}
	}}
	orch := newOrchestrator(store, cloner, indexer)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}
	failed := store.eventsOfType(ingevents.TypeFileFailed)
	if len(failed) != 1 {
		t.Fatalf("FileFailed events = %d, want 1", len(failed))
	}
	var fp ingevents.FileFailedPayload
	mustUnmarshal(t, failed[0].Payload, &fp)
	if fp.Parser != "embedding" {
		t.Errorf("parser = %q, want embedding", fp.Parser)
	}
}

// TestIngestion_HandlesEmbeddingProviderFailure covers AC-045: the embedding
// provider 500s for every file → all files failed → partially failed.
func TestIngestion_HandlesEmbeddingProviderFailure(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{"a.go": "package a\n", "b.go": "package b\n"}}
	indexer := &scriptIndexer{fail: func(string) error {
		return &job.IndexError{Parser: "embedding", Err: fmt.Errorf("HTTP 500")}
	}}
	orch := newOrchestrator(store, cloner, indexer)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := len(store.eventsOfType(ingevents.TypeIngestionJobPartiallyFailed)); got != 1 {
		t.Errorf("partially failed events = %d, want 1", got)
	}
	if got := len(store.eventsOfType(ingevents.TypeFileFailed)); got != 2 {
		t.Errorf("FileFailed events = %d, want 2", got)
	}
}

// TestIngestion_TwoConcurrentJobsDoNotCrossContaminate covers AC-044.
func TestIngestion_TwoConcurrentJobsDoNotCrossContaminate(t *testing.T) {
	run := func(project string) *memStore {
		store := newMemStore()
		id := seedJob(store, "job-"+project, project, "trig-"+project)
		cloner := &fakeCloner{files: map[string]string{
			project + "_main.go": "package " + project + "\n",
		}}
		orch := newOrchestrator(store, cloner, job.NopIndexer{})
		if err := orch.Run(context.Background(), id); err != nil {
			t.Errorf("Run(%s): %v", project, err)
		}
		return store
	}

	var wg sync.WaitGroup
	results := make([]*memStore, 2)
	projects := []string{"alpha", "beta"}
	for i, p := range projects {
		wg.Add(1)
		go func(i int, p string) { defer wg.Done(); results[i] = run(p) }(i, p)
	}
	wg.Wait()

	for i, p := range projects {
		other := projects[1-i]
		for _, e := range results[i].allEvents() {
			body := string(e.Payload)
			if strings.Contains(body, other+"_main.go") || strings.Contains(body, "/"+other+".git") {
				t.Errorf("project %s event leaked %s data: %s", p, other, body)
			}
		}
		// Each job indexed exactly its own one file.
		if got := len(results[i].eventsOfType(ingevents.TypeFileIndexed)); got != 1 {
			t.Errorf("project %s indexed %d files, want 1", p, got)
		}
	}
}

// TestSecretDetection_AWSKeyTriggerSkipAndWarning covers AC-051 at the pipeline
// level: SecretDetected (api_key) + FileSkipped(secret_detected), no chunk, no
// Indexer call for the secret file.
func TestSecretDetection_AWSKeyTriggerSkipAndWarning(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{
		"clean.go": "package main\nfunc main() {}\n",
		"creds.go": `package main` + "\n" + `var k = "AKIAIOSFODNN7EXAMPLE"` + "\n",
	}}
	indexer := &scriptIndexer{}
	orch := newOrchestrator(store, cloner, indexer)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}

	sd := store.eventsOfType(ingevents.TypeSecretDetected)
	if len(sd) != 1 {
		t.Fatalf("SecretDetected events = %d, want 1", len(sd))
	}
	var p ingevents.SecretDetectedPayload
	mustUnmarshal(t, sd[0].Payload, &p)
	if p.FilePath != "creds.go" || p.SecretType != string("api_key") {
		t.Errorf("SecretDetected payload = %+v, want creds.go/api_key", p)
	}
	// FileSkipped with reason secret_detected for the same file.
	if !hasSkip(store, "creds.go", "secret_detected") {
		t.Error("missing FileSkipped(secret_detected) for creds.go")
	}
	// The Indexer must never have been called for the secret file (no chunk, no
	// EXT-003 call).
	for _, path := range indexer.paths() {
		if path == "creds.go" {
			t.Fatal("Indexer received the secret file — secret could reach a chunk/embedding")
		}
	}
}

// TestSecretDetection_EnvFileAlwaysExcluded covers AC-053 at pipeline level.
func TestSecretDetection_EnvFileAlwaysExcluded(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{
		".env": "DATABASE_URL=postgres://u:p@h/db\nAPI_SECRET=topsecretvalue\n",
	}}
	indexer := &scriptIndexer{}
	orch := newOrchestrator(store, cloner, indexer)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}
	sd := store.eventsOfType(ingevents.TypeSecretDetected)
	if len(sd) != 1 {
		t.Fatalf("SecretDetected events = %d, want 1", len(sd))
	}
	var p ingevents.SecretDetectedPayload
	mustUnmarshal(t, sd[0].Payload, &p)
	if p.SecretType != "env_file" {
		t.Errorf("secret_type = %q, want env_file", p.SecretType)
	}
	if len(indexer.paths()) != 0 {
		t.Errorf("Indexer was called for an env file: %v", indexer.paths())
	}
}

// TestSecretDetection_NoSecretValueStoredOrSentToEmbedding covers AC-054 and the
// NoFalsePositiveOnCleanFile contract: zero secret value in any event payload or
// in any Indexer call; the clean file is indexed.
func TestSecretDetection_NoSecretValueStoredOrSentToEmbedding(t *testing.T) {
	const secretValue = "AKIAIOSFODNN7EXAMPLE"
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	cloner := &fakeCloner{files: map[string]string{
		"app.go":  "package main\nfunc Run() error { return nil }\n",
		"leak.go": `package main` + "\n" + `const token = "` + secretValue + `"` + "\n",
	}}
	indexer := &scriptIndexer{}
	orch := newOrchestrator(store, cloner, indexer)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// No event payload contains the secret value.
	for _, e := range store.allEvents() {
		if bytes.Contains(e.Payload, []byte(secretValue)) {
			t.Fatalf("secret value leaked into event %s: %s", e.EventType, e.Payload)
		}
	}
	// No Indexer call carried the secret value.
	for _, c := range indexer.receivedContent() {
		if bytes.Contains(c, []byte(secretValue)) {
			t.Fatal("secret value reached the Indexer (EXT-003 path)")
		}
	}
	// The clean file was indexed normally (AC-052).
	if got := len(store.eventsOfType(ingevents.TypeFileIndexed)); got != 1 {
		t.Errorf("FileIndexed events = %d, want 1 (clean file)", got)
	}
}

// TestSecurity_NoSecretInChunksOrLLMPayloads covers AC-081: several files with
// various secret types, none of whose values appear in any event or Indexer call.
func TestSecurity_NoSecretInChunksOrLLMPayloads(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-1", "p1", "trig-1")
	secrets := map[string]string{
		"aws.go": `var k = "AKIAIOSFODNN7EXAMPLE"`,
		"gh.go":  `var t = "ghp_` + strings.Repeat("a", 36) + `"`,
		"pk.txt": "-----BEGIN RSA PRIVATE KEY-----\nMIIEdummy\n",
		"url.go": `var d = "postgres://user:supersecretpw@host/db"`,
		".env":   "API_SECRET=anothersecretvalue\n",
	}
	files := map[string]string{"ok.go": "package main\n"}
	for k, v := range secrets {
		files[k] = v
	}
	cloner := &fakeCloner{files: files}
	indexer := &scriptIndexer{}
	orch := newOrchestrator(store, cloner, indexer)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}

	values := []string{"AKIAIOSFODNN7EXAMPLE", "ghp_" + strings.Repeat("a", 36),
		"supersecretpw", "anothersecretvalue", "MIIEdummy"}
	for _, e := range store.allEvents() {
		for _, v := range values {
			if strings.Contains(string(e.Payload), v) {
				t.Fatalf("secret %q leaked into event %s", v, e.EventType)
			}
		}
	}
	for _, c := range indexer.receivedContent() {
		for _, v := range values {
			if bytes.Contains(c, []byte(v)) {
				t.Fatalf("secret %q reached the Indexer", v)
			}
		}
	}
	if len(store.eventsOfType(ingevents.TypeSecretDetected)) != len(secrets) {
		t.Errorf("SecretDetected events = %d, want %d", len(store.eventsOfType(ingevents.TypeSecretDetected)), len(secrets))
	}
}

func hasSkip(store *memStore, path, reason string) bool {
	for _, e := range store.eventsOfType(ingevents.TypeFileSkipped) {
		var p ingevents.FileSkippedPayload
		if json.Unmarshal(e.Payload, &p) == nil && p.FilePath == path && p.SkipReason == reason {
			return true
		}
	}
	return false
}

func mustUnmarshal(t *testing.T, raw json.RawMessage, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
}
