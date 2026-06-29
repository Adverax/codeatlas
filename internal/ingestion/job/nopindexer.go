package job

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
)

// NopIndexer is the default chunk+embed stage placeholder. It is the seam
// CARD-005 fills with the real parser + embedder; here it produces a single
// chunk and a single embedding per file so the orchestration, persistence, and
// event flow are fully exercisable without the embedding model. It is reached
// ONLY for secret-free files (the secret gate runs before it), so it never sees a
// secret value (INV-008).
type NopIndexer struct{}

// Index returns a deterministic single-chunk result keyed by content hash.
func (NopIndexer) Index(_ context.Context, req IndexRequest) (IndexResult, error) {
	sum := sha256.Sum256(req.Content)
	return IndexResult{
		ChunkCount:        1,
		EmbeddingsCreated: 1,
		EmbeddingsReused:  0,
		ContentHash:       hex.EncodeToString(sum[:]),
	}, nil
}
