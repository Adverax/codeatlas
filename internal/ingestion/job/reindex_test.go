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

	prev      job.PrevSnapshot
	hasPrev   bool
	priorHash map[string]string

	carriedFiles []string
	carriedAll   int
	pruneCalls   int
	pruneStats   job.PruneStats
}

func (m *memReindex) PreviousSnapshot(_ context.Context, _, _ string) (job.PrevSnapshot, bool, error) {
	return m.prev, m.hasPrev, nil
}

func (m *memReindex) PriorFileHashes(_ context.Context, _ string) (map[string]string, error) {
	return m.priorHash, nil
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
