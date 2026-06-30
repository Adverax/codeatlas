package job_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/adverax/codeatlas/internal/ingestion/clone"
	"github.com/adverax/codeatlas/internal/ingestion/job"
	"github.com/adverax/codeatlas/internal/observability/collector"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// memStore is an in-memory Store + SnapshotStore + ConnectionResolver +
// ExclusionResolver for orchestrator tests. It runs the full pipeline without
// Postgres or Redis (the suite stays green without infrastructure).
type memStore struct {
	mu          sync.Mutex
	jobs        map[string]*job.IngestionJob
	triggers    map[string]string             // triggerEventID -> jobID
	startedJobs map[string]bool               // jobID -> job_started already emitted
	events      []platformevents.Event
	outcomes    []job.FileOutcome             // flat log (all jobs)
	outByJob    map[string][]job.FileOutcome  // jobID -> outcome rows (per-file baseline)
	snapshots   []string
	snapMeta    []memSnapshot // ordered snapshot lineage (jobID + commit)
	exclusions  []string
}

// memSnapshot records the lineage a derived reindex baseline reads (jobID + commit).
type memSnapshot struct {
	id     string
	jobID  string
	commit string
}

func newMemStore() *memStore {
	return &memStore{
		jobs:        map[string]*job.IngestionJob{},
		triggers:    map[string]string{},
		startedJobs: map[string]bool{},
		outByJob:    map[string][]job.FileOutcome{},
	}
}

func (m *memStore) CreateJob(_ context.Context, j *job.IngestionJob) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.triggers[j.TriggerEventID()]; ok {
		return job.ErrDuplicateTrigger
	}
	m.triggers[j.TriggerEventID()] = j.ID()
	m.jobs[j.ID()] = j
	return nil
}

func (m *memStore) LoadJob(_ context.Context, jobID string) (*job.IngestionJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[jobID]
	if !ok {
		return nil, job.ErrJobNotFound
	}
	return j, nil
}

// StartJob mirrors the real adapter's single-emission semantics: the job_started
// event is written EXACTLY ONCE per job. A reclaim re-entry of an already-started
// (running) job is a RESUME — it returns started=false and writes no event.
func (m *memStore) StartJob(_ context.Context, j *job.IngestionJob, started platformevents.Event) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startedJobs[j.ID()] {
		return false, nil // resume: already started, do not re-emit
	}
	m.startedJobs[j.ID()] = true
	m.events = append(m.events, started)
	return true, nil
}

func (m *memStore) SaveOutcome(_ context.Context, jobID string, o job.FileOutcome, evts []platformevents.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outcomes = append(m.outcomes, o)
	m.outByJob[jobID] = append(m.outByJob[jobID], o)
	m.events = append(m.events, evts...)
	return nil
}

func (m *memStore) CompleteJob(_ context.Context, _ *job.IngestionJob, completion platformevents.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, completion)
	return nil
}

func (m *memStore) FailJob(_ context.Context, _ *job.IngestionJob, failed platformevents.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, failed)
	return nil
}

func (m *memStore) CreateSnapshot(_ context.Context, projectID, jobID, commitHash string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := fmt.Sprintf("snap-%s-%d", projectID, len(m.snapshots)+1)
	m.snapshots = append(m.snapshots, id)
	m.snapMeta = append(m.snapMeta, memSnapshot{id: id, jobID: jobID, commit: commitHash})
	return id, nil
}

// indexedOutcomes returns the indexed (carried or freshly indexed) per-file outcome
// rows a job recorded — the per-file baseline a later reindex derives from.
func (m *memStore) indexedOutcomes(jobID string) []job.FileOutcome {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []job.FileOutcome
	for _, o := range m.outByJob[jobID] {
		if o.Outcome == job.OutcomeIndexed {
			out = append(out, o)
		}
	}
	return out
}

// latestBaselineSnapshot mirrors the real PreviousSnapshot EXISTS-outcomes guard: the
// most recent snapshot (excluding excludeJobID) whose job actually recorded indexed
// per-file outcomes. found=false means no usable prior baseline (first index).
func (m *memStore) latestBaselineSnapshot(excludeJobID string) (memSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.snapMeta) - 1; i >= 0; i-- {
		s := m.snapMeta[i]
		if s.jobID == excludeJobID {
			continue
		}
		hasOutcome := false
		for _, o := range m.outByJob[s.jobID] {
			if o.Outcome == job.OutcomeIndexed {
				hasOutcome = true
				break
			}
		}
		if hasOutcome {
			return s, true
		}
	}
	return memSnapshot{}, false
}

// copyOutcomes copies prevJobID's indexed outcome rows to newJobID (dedup by path),
// mirroring the real store's CopyFileOutcomes. Returns the rows copied.
func (m *memStore) copyOutcomes(newJobID, prevJobID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	for _, o := range m.outByJob[newJobID] {
		seen[o.Path] = true
	}
	copied := 0
	for _, o := range m.outByJob[prevJobID] {
		if o.Outcome != job.OutcomeIndexed || seen[o.Path] {
			continue
		}
		m.outByJob[newJobID] = append(m.outByJob[newJobID], o)
		seen[o.Path] = true
		copied++
	}
	return copied
}

func (m *memStore) Resolve(_ context.Context, projectID string) (job.Connection, error) {
	return job.Connection{RepositoryURL: "https://example.com/" + projectID + ".git", TokenRef: "repository_connections/" + projectID}, nil
}

func (m *memStore) Rules(_ context.Context, _ string) ([]string, error) {
	return m.exclusions, nil
}

// snapshot helpers (copy under lock).
func (m *memStore) allEvents() []platformevents.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]platformevents.Event(nil), m.events...)
}

func (m *memStore) eventsOfType(t string) []platformevents.Event {
	var out []platformevents.Event
	for _, e := range m.allEvents() {
		if e.EventType == t {
			out = append(out, e)
		}
	}
	return out
}

// fakeCloner materialises a fixed file set into a temp workspace. commit overrides
// the resolved HEAD ("" → "deadbeefcafe"), letting reindex tests drive same-commit
// vs new-commit paths.
type fakeCloner struct {
	files  map[string]string
	commit string
	err    error
}

func (f *fakeCloner) Clone(_ context.Context, _ clone.Spec) (clone.Workspace, error) {
	if f.err != nil {
		return clone.Workspace{}, f.err
	}
	dir, err := os.MkdirTemp("", "ingest-test-")
	if err != nil {
		return clone.Workspace{}, err
	}
	for p, c := range f.files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return clone.Workspace{}, err
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			return clone.Workspace{}, err
		}
	}
	commit := f.commit
	if commit == "" {
		commit = "deadbeefcafe"
	}
	return clone.Workspace{Dir: dir, CommitHash: commit}, nil
}

// staticCreds returns a fixed token (empty is fine for the fake cloner).
type staticCreds struct{ token string }

func (s staticCreds) Resolve(context.Context, string) (string, error) { return s.token, nil }

// scriptIndexer records every IndexRequest it receives and lets a test decide the
// outcome per path. It is the spy that proves no secret file ever reaches the
// chunk/embed stage (INV-008).
type scriptIndexer struct {
	mu       sync.Mutex
	received []job.IndexRequest
	fail     func(path string) error // nil => success
}

func (s *scriptIndexer) Index(_ context.Context, req job.IndexRequest) (job.IndexResult, error) {
	s.mu.Lock()
	s.received = append(s.received, req)
	s.mu.Unlock()
	if s.fail != nil {
		if err := s.fail(req.Path); err != nil {
			return job.IndexResult{}, err
		}
	}
	return job.IndexResult{ChunkCount: 1, EmbeddingsCreated: 1, ContentHash: "h-" + req.Path}, nil
}

func (s *scriptIndexer) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.received))
	for _, r := range s.received {
		out = append(out, r.Path)
	}
	return out
}

func (s *scriptIndexer) receivedContent() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]byte, 0, len(s.received))
	for _, r := range s.received {
		out = append(out, r.Content)
	}
	return out
}

// nopObserver satisfies job.Observer with no-ops.
type nopObserver struct{}

func (nopObserver) IngestionJobStarted(context.Context, string, string)                      {}
func (nopObserver) FileIndexed(context.Context, string, string)                              {}
func (nopObserver) FileSkipped(context.Context, string, string, string)                      {}
func (nopObserver) FileFailed(context.Context, string, string, string)                       {}
func (nopObserver) IngestionJobFailed(context.Context, string, string, string)               {}
func (nopObserver) IngestionJobCompleted(context.Context, string, collector.IngestionResult) {}
func (nopObserver) IngestionJobPartiallyFailed(context.Context, string, collector.IngestionResult) {
}
func (nopObserver) StaleChunkPruned(context.Context, string, int, int) {}

// newOrchestrator wires an orchestrator over the given store, cloner and indexer.
func newOrchestrator(store *memStore, cloner clone.Cloner, indexer job.Indexer) *job.Orchestrator {
	return job.NewOrchestrator(job.Deps{
		Store:       store,
		Cloner:      cloner,
		Credentials: staticCreds{},
		Exclusions:  store,
		Connections: store,
		Indexer:     indexer,
		Snapshots:   store,
		Observer:    nopObserver{},
	})
}

// seedJob creates a pending job in the store and returns its id.
func seedJob(store *memStore, jobID, projectID, triggerID string) string {
	j, err := job.New(job.NewParams{
		ID:             jobID,
		ProjectID:      projectID,
		TriggerEventID: triggerID,
		TriggerReason:  job.TriggerRepositoryConnected,
		RepositoryURL:  "https://example.com/" + projectID + ".git",
		TokenRef:       "repository_connections/" + projectID,
	})
	if err != nil {
		panic(err)
	}
	_ = store.CreateJob(context.Background(), &j)
	return jobID
}
