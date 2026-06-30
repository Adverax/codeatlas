package job_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"sync"
	"testing"

	"github.com/adverax/codeatlas/internal/ingestion/clone"
	ingevents "github.com/adverax/codeatlas/internal/ingestion/events"
	"github.com/adverax/codeatlas/internal/ingestion/job"
)

// hashContent mirrors the orchestrator's file-level content hash (SHA-256 of the
// raw bytes) so a test can seed a prior snapshot's per-file hashes deterministically.
func hashContent(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// memReindex is an in-memory job.ReindexStore for orchestrator reindex tests. It
// records carry-forward links and prune calls so a test can assert that only
// changed/added files were (re)processed and unchanged files were carried forward.
type memReindex struct {
	mu sync.Mutex

	// Hardcoded baseline (used when backend == nil): the legacy single-hop tests set
	// these directly.
	prev      job.PrevSnapshot
	hasPrev   bool
	priorHash map[string]string

	// backend, when set, DERIVES the baseline from the per-file outcome rows previous
	// hops actually wrote (via memStore). This is what makes a multi-hop reindex test
	// genuine: hop C's baseline reflects what hop B persisted, so the test distinguishes
	// the fixed carry-forward-outcome behaviour from the old (outcome-less) bug.
	backend *memStore

	carriedFiles []string
	carriedAll   int
	copyCalls    int
	pruneCalls   int
	pruneStats   job.PruneStats
}

func (m *memReindex) PreviousSnapshot(_ context.Context, _, excludeJobID string) (job.PrevSnapshot, bool, error) {
	if m.backend == nil {
		return m.prev, m.hasPrev, nil
	}
	s, ok := m.backend.latestBaselineSnapshot(excludeJobID)
	if !ok {
		return job.PrevSnapshot{}, false, nil
	}
	return job.PrevSnapshot{SnapshotID: s.id, JobID: s.jobID, CommitHash: s.commit}, true, nil
}

func (m *memReindex) PriorFileHashes(_ context.Context, prevJobID string) (map[string]string, error) {
	if m.backend == nil {
		return m.priorHash, nil
	}
	out := map[string]string{}
	for _, o := range m.backend.indexedOutcomes(prevJobID) {
		if o.ContentHash != "" {
			out[o.Path] = o.ContentHash
		}
	}
	return out, nil
}

func (m *memReindex) CarryForwardFile(_ context.Context, _, _, filePath string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.carriedFiles = append(m.carriedFiles, filePath)
	return 1, nil
}

func (m *memReindex) CarryForwardAll(_ context.Context, _, _ string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.carriedAll++
	return 0, nil
}

func (m *memReindex) CopyFileOutcomes(_ context.Context, newJobID, prevJobID string) (int, error) {
	m.mu.Lock()
	m.copyCalls++
	m.mu.Unlock()
	if m.backend == nil {
		return 0, nil
	}
	return m.backend.copyOutcomes(newJobID, prevJobID), nil
}

func (m *memReindex) PruneStaleChunks(_ context.Context, _ job.PruneParams) (job.PruneStats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneCalls++
	return m.pruneStats, nil
}

func (m *memReindex) carried() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := append([]string(nil), m.carriedFiles...)
	sort.Strings(out)
	return out
}

func newReindexOrchestrator(store *memStore, cloner clone.Cloner, indexer job.Indexer, reindex job.ReindexStore) *job.Orchestrator {
	return job.NewOrchestrator(job.Deps{
		Store:       store,
		Cloner:      cloner,
		Credentials: staticCreds{},
		Exclusions:  store,
		Connections: store,
		Indexer:     indexer,
		Snapshots:   store,
		Reindex:     reindex,
		Observer:    nopObserver{},
	})
}

// TestReindex_ProcessesOnlyChangedFiles covers AC-039 (FR-014): on a new commit,
// only changed/added files run the chunk→embed pipeline (FileIndexed emitted for
// them only); unchanged files are carried forward without re-embedding.
func TestReindex_ProcessesOnlyChangedFiles(t *testing.T) {
	const (
		unchangedA = "package a\nfunc A() {}\n"
		unchangedB = "package b\nfunc B() {}\n"
		oldC       = "package c\nfunc C() {}\n"
		newC       = "package c\nfunc C() int { return 1 }\n"
		addedD     = "package d\nfunc D() {}\n"
	)
	store := newMemStore()
	id := seedJob(store, "job-2", "p1", "trig-2")
	cloner := &fakeCloner{
		commit: "newcommit",
		files: map[string]string{
			"a.go": unchangedA, // unchanged
			"b.go": unchangedB, // unchanged
			"c.go": newC,       // modified
			"d.go": addedD,     // added
		},
	}
	reindex := &memReindex{
		prev:    job.PrevSnapshot{SnapshotID: "s1", JobID: "prevjob", CommitHash: "oldcommit"},
		hasPrev: true,
		priorHash: map[string]string{
			"a.go": hashContent(unchangedA),
			"b.go": hashContent(unchangedB),
			"c.go": hashContent(oldC),      // differs from newC → changed
			"e.go": hashContent("deleted"), // deleted (absent from workspace)
		},
	}
	idx := &scriptIndexer{}
	orch := newReindexOrchestrator(store, cloner, idx, reindex)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Only the modified + added files reach the chunk/embed pipeline.
	gotProcessed := idx.paths()
	sort.Strings(gotProcessed)
	wantProcessed := []string{"c.go", "d.go"}
	if !equalStrings(gotProcessed, wantProcessed) {
		t.Errorf("processed files = %v, want %v", gotProcessed, wantProcessed)
	}

	// FileIndexed is emitted ONLY for the (re)processed files (AC-039).
	if n := len(store.eventsOfType(ingevents.TypeFileIndexed)); n != 2 {
		t.Errorf("FileIndexed events = %d, want 2 (changed+added only)", n)
	}

	// Unchanged files are carried forward with zero embedding calls.
	if got := reindex.carried(); !equalStrings(got, []string{"a.go", "b.go"}) {
		t.Errorf("carried-forward files = %v, want [a.go b.go]", got)
	}

	// A retention prune runs at the end of the reindex.
	if reindex.pruneCalls != 1 {
		t.Errorf("prune calls = %d, want 1", reindex.pruneCalls)
	}
}

// TestReindex_SameCommitHashProducesNoDuplicates covers AC-040 / AC-082 / NFR-006:
// reindexing the SAME commit reprocesses nothing — no embedding calls, no
// FileIndexed events — and completes with files_indexed=0, embeddings_created=0.
func TestReindex_SameCommitHashProducesNoDuplicates(t *testing.T) {
	store := newMemStore()
	id := seedJob(store, "job-3", "p1", "trig-3")
	cloner := &fakeCloner{
		commit: "samecommit",
		files:  map[string]string{"a.go": "package a\nfunc A() {}\n"},
	}
	reindex := &memReindex{
		prev:    job.PrevSnapshot{SnapshotID: "s1", JobID: "prevjob", CommitHash: "samecommit"},
		hasPrev: true,
	}
	idx := &scriptIndexer{}
	orch := newReindexOrchestrator(store, cloner, idx, reindex)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := idx.paths(); len(got) != 0 {
		t.Errorf("processed files = %v, want none (same commit)", got)
	}
	if n := len(store.eventsOfType(ingevents.TypeFileIndexed)); n != 0 {
		t.Errorf("FileIndexed events = %d, want 0", n)
	}
	if reindex.carriedAll != 1 {
		t.Errorf("CarryForwardAll calls = %d, want 1 (same-commit fast path)", reindex.carriedAll)
	}

	completed := store.eventsOfType(ingevents.TypeIngestionJobCompleted)
	if len(completed) != 1 {
		t.Fatalf("IngestionJobCompleted events = %d, want 1", len(completed))
	}
	var p ingevents.JobCompletedPayload
	mustUnmarshal(t, completed[0].Payload, &p)
	if p.FilesIndexed != 0 || p.EmbeddingsCreated != 0 {
		t.Errorf("completion = files_indexed:%d embeddings_created:%d, want 0/0 (AC-040)",
			p.FilesIndexed, p.EmbeddingsCreated)
	}
	if p.SnapshotID == "" {
		t.Error("same-commit reindex must still create a snapshot (INV-005)")
	}
}

// TestReindex_RemovesChunksForDeletedFiles covers AC-041 (FR-014): a file present in
// the previous snapshot but deleted in the new commit is never carried forward, so
// its chunks are absent from the new snapshot's active set.
func TestReindex_RemovesChunksForDeletedFiles(t *testing.T) {
	const keptA = "package a\nfunc A() {}\n"
	store := newMemStore()
	id := seedJob(store, "job-4", "p1", "trig-4")
	cloner := &fakeCloner{
		commit: "newcommit",
		files:  map[string]string{"a.go": keptA}, // deleted.go removed in this commit
	}
	reindex := &memReindex{
		prev:    job.PrevSnapshot{SnapshotID: "s1", JobID: "prevjob", CommitHash: "oldcommit"},
		hasPrev: true,
		priorHash: map[string]string{
			"a.go":       hashContent(keptA),
			"deleted.go": hashContent("package gone\n"),
		},
	}
	idx := &scriptIndexer{}
	orch := newReindexOrchestrator(store, cloner, idx, reindex)

	if err := orch.Run(context.Background(), id); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The deleted file is neither reprocessed nor carried forward into the new snapshot.
	for _, p := range idx.paths() {
		if p == "deleted.go" {
			t.Errorf("deleted.go was reprocessed; want absent")
		}
	}
	carried := reindex.carried()
	if !equalStrings(carried, []string{"a.go"}) {
		t.Errorf("carried-forward = %v, want [a.go] (deleted.go must NOT be carried)", carried)
	}
}

// hashingIndexer mirrors scriptIndexer but returns ContentHash =
// job.FileContentHash(req.Content) — exactly what the production index.Indexer stores
// on the per-file outcome row. That makes its persisted outcome hashes line up with
// the orchestrator's unchanged-file delta ACROSS reindex hops, so a multi-hop test
// exercises real carry-forward detection instead of hardcoded hashes.
type hashingIndexer struct {
	mu       sync.Mutex
	received []string
}

func (h *hashingIndexer) Index(_ context.Context, req job.IndexRequest) (job.IndexResult, error) {
	h.mu.Lock()
	h.received = append(h.received, req.Path)
	h.mu.Unlock()
	return job.IndexResult{ChunkCount: 1, EmbeddingsCreated: 1, ContentHash: job.FileContentHash(req.Content)}, nil
}

func (h *hashingIndexer) paths() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := append([]string(nil), h.received...)
	sort.Strings(out)
	return out
}

// runReindexHop runs one reindex job end to end against the shared backend, deriving
// its baseline from the outcome rows previous hops wrote (memReindex.backend = store).
func runReindexHop(t *testing.T, store *memStore, jobID, trigger, commit string, files map[string]string) (*hashingIndexer, *memReindex) {
	t.Helper()
	seedJob(store, jobID, "p1", trigger)
	idx := &hashingIndexer{}
	reindex := &memReindex{backend: store}
	orch := newReindexOrchestrator(store, &fakeCloner{commit: commit, files: files}, idx, reindex)
	if err := orch.Run(context.Background(), jobID); err != nil {
		t.Fatalf("hop %s Run: %v", jobID, err)
	}
	return idx, reindex
}

// TestReindex_TwoHopCarryForwardKeepsBaseline is the regression guard for the per-file
// carry-forward outcome write (FR-014, AC-039 across hops). It runs three consecutive
// reindexes — A (real) → B (incremental) → C (incremental) — where the files unchanged
// in B stay unchanged in C. Because B PERSISTS a carry-forward outcome row for each
// unchanged file (without a FileIndexed event), C's baseline — derived from B's
// outcomes — is COMPLETE, so C carries every file forward with no re-chunk and no
// FileIndexed event. With the old (outcome-less) carry-forward, B would record outcomes
// only for the changed file and C would wrongly re-chunk the carried files and emit
// FileIndexed for them.
func TestReindex_TwoHopCarryForwardKeepsBaseline(t *testing.T) {
	const (
		a1 = "package a\nfunc A() {}\n"
		b1 = "package b\nfunc B() {}\n"
		c1 = "package c\nfunc C() {}\n"
		c2 = "package c\nfunc C() int { return 1 }\n"
	)
	store := newMemStore()

	// Hop A — first (real) full index of three files at commit cA.
	idxA, _ := runReindexHop(t, store, "jobA", "trigA", "cA",
		map[string]string{"a.go": a1, "b.go": b1, "c.go": c1})
	if got := idxA.paths(); !equalStrings(got, []string{"a.go", "b.go", "c.go"}) {
		t.Fatalf("hop A processed = %v, want all three (full index)", got)
	}

	// Hop B — incremental at commit cB: a.go & b.go unchanged, c.go modified.
	idxB, reindexB := runReindexHop(t, store, "jobB", "trigB", "cB",
		map[string]string{"a.go": a1, "b.go": b1, "c.go": c2})
	if got := idxB.paths(); !equalStrings(got, []string{"c.go"}) {
		t.Errorf("hop B re-chunked = %v, want [c.go] only", got)
	}
	if got := reindexB.carried(); !equalStrings(got, []string{"a.go", "b.go"}) {
		t.Errorf("hop B carried = %v, want [a.go b.go]", got)
	}

	// Hop C — incremental at commit cC: ALL three now unchanged vs hop B. This only
	// holds if hop B persisted carry-forward outcomes for a.go & b.go (the fix).
	beforeC := len(store.eventsOfType(ingevents.TypeFileIndexed))
	idxC, reindexC := runReindexHop(t, store, "jobC", "trigC", "cC",
		map[string]string{"a.go": a1, "b.go": b1, "c.go": c2})
	if got := idxC.paths(); len(got) != 0 {
		t.Errorf("hop C re-chunked = %v, want none (all unchanged via B's baseline)", got)
	}
	if got := reindexC.carried(); !equalStrings(got, []string{"a.go", "b.go", "c.go"}) {
		t.Errorf("hop C carried = %v, want [a.go b.go c.go]", got)
	}
	if afterC := len(store.eventsOfType(ingevents.TypeFileIndexed)); afterC != beforeC {
		t.Errorf("hop C emitted %d FileIndexed events, want 0 (carry-forward emits none)", afterC-beforeC)
	}
}

// TestReindex_FastPathKeepsUsableBaseline covers the same-commit fast path: it must
// copy the prior job's per-file outcomes forward (CopyFileOutcomes) so its snapshot is
// NOT outcome-less. Otherwise PreviousSnapshot's EXISTS-outcomes guard would skip it
// and a later reindex would lose / age out the last real baseline. After the fast-path
// hop, a subsequent new-commit reindex must still carry an unchanged file forward off
// the fast-path job's baseline.
func TestReindex_FastPathKeepsUsableBaseline(t *testing.T) {
	const a1 = "package a\nfunc A() {}\n"
	store := newMemStore()

	// Hop A — real index at commit cX.
	runReindexHop(t, store, "jobA", "trigA", "cX", map[string]string{"a.go": a1})

	// Hop B — SAME commit cX: the whole-job fast path copies A's outcomes forward.
	_, reindexB := runReindexHop(t, store, "jobB", "trigB", "cX", map[string]string{"a.go": a1})
	if reindexB.carriedAll != 1 {
		t.Errorf("hop B CarryForwardAll calls = %d, want 1 (same-commit fast path)", reindexB.carriedAll)
	}
	if reindexB.copyCalls != 1 {
		t.Errorf("hop B CopyFileOutcomes calls = %d, want 1 (fast path copies baseline)", reindexB.copyCalls)
	}
	if got := len(store.indexedOutcomes("jobB")); got != 1 {
		t.Errorf("hop B indexed outcomes = %d, want 1 (A's baseline copied forward)", got)
	}

	// The fast-path job B is itself a usable baseline (not outcome-less).
	if _, ok := store.latestBaselineSnapshot("jobC"); !ok {
		t.Fatal("no usable baseline after fast path; the fast-path snapshot was outcome-less")
	}

	// Hop C — new commit cY, a.go still unchanged: it carries forward off B's baseline
	// with no re-chunk, proving the fast path preserved a usable delta baseline.
	idxC, reindexC := runReindexHop(t, store, "jobC", "trigC", "cY", map[string]string{"a.go": a1})
	if got := idxC.paths(); len(got) != 0 {
		t.Errorf("hop C re-chunked = %v, want none (unchanged off fast-path baseline)", got)
	}
	if got := reindexC.carried(); !equalStrings(got, []string{"a.go"}) {
		t.Errorf("hop C carried = %v, want [a.go]", got)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
