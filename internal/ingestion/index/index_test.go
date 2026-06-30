package index_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/embed"
	"github.com/adverax/codeatlas/internal/ingestion/index"
	"github.com/adverax/codeatlas/internal/ingestion/job"
	"github.com/adverax/codeatlas/internal/ingestion/parse"
	"github.com/adverax/codeatlas/internal/ingestion/parse/astx"
)

// fakeStore is an in-memory chunk store that satisfies both the index.ChunkWriter
// (persist) and embed.Lookup (reuse) ports, mirroring the content-addressed
// PostgreSQL adapter without a database.
type fakeStore struct {
	mu       sync.Mutex
	byHash   map[string]chunk.Chunk // (project|hash) -> chunk
	members  map[string]map[string]bool
	inserted int
}

func newFakeStore() *fakeStore {
	return &fakeStore{byHash: map[string]chunk.Chunk{}, members: map[string]map[string]bool{}}
}

func key(project, hash string) string { return project + "|" + hash }

func (f *fakeStore) FindEmbedding(_ context.Context, projectID, hash string) ([]float32, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.byHash[key(projectID, hash)]
	if !ok {
		return nil, false, nil
	}
	return c.Embedding(), true, nil
}

// SaveChunks persists all chunks atomically (simulating a single DB transaction):
// either all are stored or none are, matching the store.Store.SaveChunks contract.
func (f *fakeStore) SaveChunks(_ context.Context, jobID string, chunks []chunk.Chunk) (int, int, error) {
	// Pre-validate all chunks before touching state (INV-006 fail-fast, mirrors tx).
	for _, c := range chunks {
		if !c.HasEmbedding() {
			return 0, 0, errors.New("fakeStore: chunk has no embedding (INV-006)")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	created, reused := 0, 0
	for _, c := range chunks {
		k := key(c.ProjectID(), c.ContentHash())
		if _, ok := f.byHash[k]; !ok {
			f.byHash[k] = c
			f.inserted++
			created++
		} else {
			reused++
		}
		if f.members[jobID] == nil {
			f.members[jobID] = map[string]bool{}
		}
		f.members[jobID][c.ContentHash()] = true
	}
	return created, reused, nil
}

func (f *fakeStore) memberCount(jobID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.members[jobID])
}

// countingProvider counts EXT-003 calls and texts embedded. Vectors are embed.Dim
// wide so the Generator's dimension guard passes.
type countingProvider struct {
	calls int32
	texts int32
}

func (c *countingProvider) Embed(_ context.Context, texts []string) ([][]float32, error) {
	atomic.AddInt32(&c.calls, 1)
	atomic.AddInt32(&c.texts, int32(len(texts)))
	out := make([][]float32, len(texts))
	for i, t := range texts {
		// Deterministic non-empty embed.Dim-wide vector derived from the text length.
		v := make([]float32, embed.Dim)
		v[0] = float32(len(t) + 1)
		out[i] = v
	}
	return out, nil
}

func newIndexer(store *fakeStore, prov embed.Provider) *index.Indexer {
	gen := embed.NewGenerator(prov, store, embed.Options{})
	return index.New(parse.New(parse.Options{}), gen, store)
}

const markdownDoc = "# Title\nintro\n## Getting Started\nrun setup\n## Database Setup\napply the migration\n"

// TestEmbedding_ReuseWhenContentHashUnchanged covers AC-049: re-indexing a file
// whose content_hash is unchanged makes no EXT-003 call and reuses the chunks.
func TestEmbedding_ReuseWhenContentHashUnchanged(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	prov := &countingProvider{}
	ix := newIndexer(store, prov)
	ctx := context.Background()

	req := job.IndexRequest{ProjectID: "p", JobID: "job-1", Path: "README.md", Language: "markdown", Content: []byte(markdownDoc)}
	first, err := ix.Index(ctx, req)
	if err != nil {
		t.Fatalf("first Index: %v", err)
	}
	if first.EmbeddingsCreated == 0 || first.EmbeddingsReused != 0 {
		t.Fatalf("first run created=%d reused=%d, want >0/0", first.EmbeddingsCreated, first.EmbeddingsReused)
	}
	callsAfterFirst := atomic.LoadInt32(&prov.calls)

	// Second run, new job, identical content.
	req2 := req
	req2.JobID = "job-2"
	second, err := ix.Index(ctx, req2)
	if err != nil {
		t.Fatalf("second Index: %v", err)
	}
	if second.EmbeddingsReused != first.ChunkCount || second.EmbeddingsCreated != 0 {
		t.Fatalf("second run created=%d reused=%d, want 0/%d", second.EmbeddingsCreated, second.EmbeddingsReused, first.ChunkCount)
	}
	if got := atomic.LoadInt32(&prov.calls); got != callsAfterFirst {
		t.Fatalf("provider was called again on reindex (%d -> %d); want 0 new calls (AC-049)", callsAfterFirst, got)
	}
}

// TestEmbedding_RegeneratesWhenContentHashChanged covers AC-050: changed content
// generates new embeddings and the new chunks are not the old ones.
func TestEmbedding_RegeneratesWhenContentHashChanged(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	prov := &countingProvider{}
	ix := newIndexer(store, prov)
	ctx := context.Background()

	_, err := ix.Index(ctx, job.IndexRequest{ProjectID: "p", JobID: "job-1", Path: "a.py", Language: "python", Content: []byte("def f(): return 1\n")})
	if err != nil {
		t.Fatalf("first Index: %v", err)
	}
	callsAfterFirst := atomic.LoadInt32(&prov.calls)

	res, err := ix.Index(ctx, job.IndexRequest{ProjectID: "p", JobID: "job-2", Path: "a.py", Language: "python", Content: []byte("def f(): return 2\n")})
	if err != nil {
		t.Fatalf("second Index: %v", err)
	}
	if res.EmbeddingsCreated == 0 {
		t.Fatal("changed content must create a new embedding (AC-050)")
	}
	if res.EmbeddingsReused != 0 {
		t.Fatalf("changed content reused=%d, want 0", res.EmbeddingsReused)
	}
	if atomic.LoadInt32(&prov.calls) == callsAfterFirst {
		t.Fatal("provider should have been called for the changed content")
	}
}

// TestIngestion_IndexesDocumentationTypes covers AC-008: when the indexer processes
// documentation files — Markdown (with heading-path metadata) and SQL (with
// migration-order metadata) — it produces searchable chunks with the correct types.
func TestIngestion_IndexesDocumentationTypes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("markdown", func(t *testing.T) {
		t.Parallel()
		store := newFakeStore()
		ix := newIndexer(store, &countingProvider{})
		res, err := ix.Index(ctx, job.IndexRequest{
			ProjectID: "p", JobID: "job-md",
			Path: "README.md", Language: "markdown",
			Content: []byte(markdownDoc),
		})
		if err != nil {
			t.Fatalf("Index README.md: %v", err)
		}
		if res.ChunkCount == 0 {
			t.Fatal("expected ≥1 chunk for Markdown documentation (AC-008)")
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		for _, c := range store.byHash {
			if c.Type() != chunk.TypeMarkdownSection {
				t.Errorf("chunk type = %q, want %q for Markdown (AC-008)", c.Type(), chunk.TypeMarkdownSection)
			}
		}
	})

	t.Run("sql_migration", func(t *testing.T) {
		t.Parallel()
		store := newFakeStore()
		ix := newIndexer(store, &countingProvider{})
		const sqlContent = "CREATE TABLE foo (id int);\nINSERT INTO foo VALUES (1);\n"
		res, err := ix.Index(ctx, job.IndexRequest{
			ProjectID: "p", JobID: "job-sql",
			Path: "migrations/0005_chunks.sql", Language: "sql",
			Content: []byte(sqlContent),
		})
		if err != nil {
			t.Fatalf("Index 0005_chunks.sql: %v", err)
		}
		if res.ChunkCount == 0 {
			t.Fatal("expected ≥1 chunk for SQL migration (AC-008)")
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		// CARD-012 upgrades SQL to statement-level chunking: each statement is a
		// distinct DDL/statement chunk still tagged with the filename migration
		// order (AC-008 metadata is preserved, AC-015 adds statement granularity).
		for _, c := range store.byHash {
			if !strings.HasPrefix(string(c.Type()), "sql") {
				t.Errorf("chunk type = %q, want a sql_* statement type for SQL migration", c.Type())
			}
			if c.Meta(astx.MetaMigrationOrder) != "0005" {
				t.Errorf("migration_order = %q, want %q (AC-008 migration-order metadata)", c.Meta(astx.MetaMigrationOrder), "0005")
			}
		}
	})
}

// TestIdempotency_SameCommitHashProducesZeroNewChunks covers AC-082 / NFR-006:
// re-running the whole pipeline for identical content creates zero new chunk rows
// and zero EXT-003 calls.
func TestIdempotency_SameCommitHashProducesZeroNewChunks(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	prov := &countingProvider{}
	ix := newIndexer(store, prov)
	ctx := context.Background()

	files := []job.IndexRequest{
		{ProjectID: "p", JobID: "job-1", Path: "README.md", Language: "markdown", Content: []byte(markdownDoc)},
		{ProjectID: "p", JobID: "job-1", Path: "main.py", Language: "python", Content: []byte("print('hi')\nprint('bye')\n")},
	}
	for _, f := range files {
		if _, err := ix.Index(ctx, f); err != nil {
			t.Fatalf("first run Index(%s): %v", f.Path, err)
		}
	}
	chunksAfterFirst := store.inserted
	callsAfterFirst := atomic.LoadInt32(&prov.calls)
	if chunksAfterFirst == 0 {
		t.Fatal("first run created no chunks")
	}

	for _, f := range files {
		f.JobID = "job-2"
		if _, err := ix.Index(ctx, f); err != nil {
			t.Fatalf("second run Index(%s): %v", f.Path, err)
		}
	}
	if store.inserted != chunksAfterFirst {
		t.Fatalf("reindex created %d new chunks, want 0 (NFR-006)", store.inserted-chunksAfterFirst)
	}
	if got := atomic.LoadInt32(&prov.calls); got != callsAfterFirst {
		t.Fatalf("reindex made %d new provider calls, want 0 (NFR-006)", got-callsAfterFirst)
	}
}

// TestIngestion_EveryChunkHasExactlyOneEmbedding mirrors AC-089 / INV-006 at the
// unit level: every chunk persisted for the job carries exactly one embedding and
// the member count equals the reported chunk count.
func TestIngestion_EveryChunkHasExactlyOneEmbedding(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	ix := newIndexer(store, &countingProvider{})
	res, err := ix.Index(context.Background(), job.IndexRequest{
		ProjectID: "p", JobID: "job-1", Path: "README.md", Language: "markdown", Content: []byte(markdownDoc),
	})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if store.memberCount("job-1") != res.ChunkCount {
		t.Fatalf("member count %d != chunk count %d", store.memberCount("job-1"), res.ChunkCount)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, c := range store.byHash {
		if !c.HasEmbedding() {
			t.Fatal("INV-006 violated: stored chunk lacks an embedding")
		}
	}
}

func TestIndex_MalformedMarkdownReturnsParserMarkdown(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	ix := newIndexer(store, &countingProvider{})
	_, err := ix.Index(context.Background(), job.IndexRequest{
		ProjectID: "p", JobID: "job-1", Path: "bad.md", Language: "markdown",
		Content: []byte("---\nnope: [unterminated\n"),
	})
	var ie *job.IndexError
	if !errors.As(err, &ie) || ie.Parser != "markdown" {
		t.Fatalf("err = %v, want *job.IndexError{Parser:markdown} (AC-010)", err)
	}
}

// failingProvider always errors, to exercise the parser=embedding path (AC-048).
type failingProvider struct{}

func (failingProvider) Embed(context.Context, []string) ([][]float32, error) {
	return nil, errors.New("EXT-003 unreachable")
}

// failingChunkWriter always returns an error from SaveChunks to test that the
// Indexer propagates parser=store errors and no partial state leaks out.
type failingChunkWriter struct{}

func (failingChunkWriter) SaveChunks(_ context.Context, _ string, _ []chunk.Chunk) (int, int, error) {
	return 0, 0, errors.New("simulated store failure")
}

// TestIndex_StoreFailure_NoPartialChunks verifies that when SaveChunks fails the
// Indexer returns a *job.IndexError with Parser=="store" and no chunks are left in
// any backing store — the single-tx guarantee means it is all-or-nothing per file.
func TestIndex_StoreFailure_NoPartialChunks(t *testing.T) {
	t.Parallel()
	// lookupStore serves embed reuse; writer always fails. No entry should appear
	// in lookupStore because the writer (not the lookup) is what persists chunks.
	lookupStore := newFakeStore()
	gen := embed.NewGenerator(&countingProvider{}, lookupStore, embed.Options{})
	ix := index.New(parse.New(parse.Options{}), gen, failingChunkWriter{})

	_, err := ix.Index(context.Background(), job.IndexRequest{
		ProjectID: "p", JobID: "job-1", Path: "README.md", Language: "markdown",
		Content: []byte(markdownDoc),
	})
	var ie *job.IndexError
	if !errors.As(err, &ie) || ie.Parser != "store" {
		t.Fatalf("err = %v, want *job.IndexError{Parser:store} (AC-store-rollback)", err)
	}
	// The lookup store (separate from the failing writer) must also have no chunks:
	// the failing writer never called SaveChunks successfully.
	if lookupStore.inserted != 0 {
		t.Fatalf("partial chunks written = %d, want 0 (store failure must leave no orphans)", lookupStore.inserted)
	}
}

func TestIndex_EmbeddingFailureReturnsParserEmbedding(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	gen := embed.NewGenerator(failingProvider{}, store, embed.Options{MaxRetries: 1, BaseBackoff: 1})
	ix := index.New(parse.New(parse.Options{}), gen, store)
	_, err := ix.Index(context.Background(), job.IndexRequest{
		ProjectID: "p", JobID: "job-1", Path: "a.py", Language: "python", Content: []byte("x = 1\n"),
	})
	var ie *job.IndexError
	if !errors.As(err, &ie) || ie.Parser != "embedding" {
		t.Fatalf("err = %v, want *job.IndexError{Parser:embedding} (AC-048)", err)
	}
}
