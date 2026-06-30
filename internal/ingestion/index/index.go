// Package index wires the text-level chunk→embed→store pipeline into the
// internal/ingestion/job Indexer seam (the port CARD-004 stubbed with NopIndexer)
// for the CTX-002 Ingestion bounded context.
//
// For one secret-free candidate file it: (1) chunks the content (COMP-012,
// parse), (2) deduplicates chunks by content_hash within the file (INV-007,
// chunk.Set), (3) resolves an embedding per distinct chunk — reusing a prior one
// when the content_hash is unchanged, else calling EXT-003 in batches (COMP-013,
// embed), and (4) persists each embedded chunk and links it to the job's snapshot
// (COMP-014, store). It returns the per-file tallies the orchestrator folds into
// the IngestionJobCompleted event.
package index

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/embed"
	"github.com/adverax/codeatlas/internal/ingestion/job"
	"github.com/adverax/codeatlas/internal/ingestion/parse"
)

// Chunker is the parser/chunker surface (satisfied by *parse.Chunker).
type Chunker interface {
	Chunk(projectID, filePath, language string, content []byte) ([]chunk.Chunk, error)
}

// Embedder resolves reuse + EXT-003 embeddings for a set of chunk texts (satisfied
// by *embed.Generator).
type Embedder interface {
	Generate(ctx context.Context, projectID string, items []embed.Item) (embed.Result, error)
}

// ChunkWriter persists all of a file's embedded chunks and links them to a job in a
// single transaction (satisfied by *store.Store). A mid-file error rolls back the
// entire file — no orphan members are committed (INV-007).
type ChunkWriter interface {
	SaveChunks(ctx context.Context, jobID string, chunks []chunk.Chunk) (created, reused int, err error)
}

// Indexer is the real chunk+embed stage. It satisfies job.Indexer.
type Indexer struct {
	chunker  Chunker
	embedder Embedder
	writer   ChunkWriter
}

// Compile-time assertion that Indexer satisfies the orchestrator's port.
var _ job.Indexer = (*Indexer)(nil)

// New builds an Indexer from its collaborators. All three are required.
func New(chunker Chunker, embedder Embedder, writer ChunkWriter) *Indexer {
	return &Indexer{chunker: chunker, embedder: embedder, writer: writer}
}

// Index chunks, embeds and stores one file. A chunking failure is returned as an
// *job.IndexError with the parser stage (e.g. parser=markdown for AC-010); an
// EXT-003 failure as parser=embedding (AC-048); a persistence failure as
// parser=store. On success it returns the chunk count and the created/reused
// embedding tallies. A file that yields no chunks (e.g. all-whitespace) returns a
// zero-chunk result with no error.
func (ix *Indexer) Index(ctx context.Context, req job.IndexRequest) (job.IndexResult, error) {
	raw, err := ix.chunker.Chunk(req.ProjectID, req.Path, req.Language, req.Content)
	if err != nil {
		return job.IndexResult{}, &job.IndexError{Parser: parserLabel(req.Language, err), Err: err}
	}

	// Deduplicate within the file so a repeated chunk is embedded/stored once
	// (INV-007).
	set := chunk.NewSet()
	for _, c := range raw {
		set.Add(c)
	}
	distinct := set.Chunks()
	if len(distinct) == 0 {
		return job.IndexResult{ContentHash: fileHash(req.Content)}, nil
	}

	items := make([]embed.Item, len(distinct))
	for i, c := range distinct {
		items[i] = embed.Item{ContentHash: c.ContentHash(), Text: c.Content()}
	}

	res, err := ix.embedder.Generate(ctx, req.ProjectID, items)
	if err != nil {
		return job.IndexResult{}, &job.IndexError{Parser: "embedding", Err: err}
	}

	// Attach embeddings to all chunks before the single-tx persist so a store error
	// rolls back the entire file (no orphan members committed).
	embedded := make([]chunk.Chunk, len(distinct))
	for i, c := range distinct {
		ec, eerr := c.Embed(res.Vectors[i])
		if eerr != nil {
			return job.IndexResult{}, &job.IndexError{Parser: "embedding", Err: eerr}
		}
		embedded[i] = ec
	}

	if _, _, serr := ix.writer.SaveChunks(ctx, req.JobID, embedded); serr != nil {
		return job.IndexResult{}, &job.IndexError{Parser: "store", Err: serr}
	}

	return job.IndexResult{
		ChunkCount:        len(distinct),
		EmbeddingsCreated: res.Created,
		EmbeddingsReused:  res.ReusedN,
		ContentHash:       fileHash(req.Content),
	}, nil
}

// parserLabel maps a file's language to the FileFailed parser label for a chunking
// error. Text-level stages report markdown/sql/text (Go/Java AST is CARD-012).
func parserLabel(language string, err error) string {
	var pe *parse.Error
	if errors.As(err, &pe) && pe.Parser != "" {
		return pe.Parser
	}
	switch strings.ToLower(language) {
	case "markdown":
		return "markdown"
	case "sql":
		return "sql"
	default:
		return "text"
	}
}

// fileHash is the file-level content_hash stored on the per-file outcome row. It is
// the FR-014 file-level delta key: an incremental reindex treats a file as UNCHANGED
// when its fresh content hashes to this same value (driving unchanged-file detection),
// so it MUST stay byte-for-byte identical to job.FileContentHash — the coupling pinned
// by TestFileHash_MatchesOrchestrator. Per-chunk reuse is a separate mechanism keyed
// by per-chunk content hashes (ADR-0005).
func fileHash(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
