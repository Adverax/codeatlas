package embed

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
)

// Dim is the embedding dimensionality the pipeline persists (pgvector vector(Dim),
// ADR-0013). The REST provider must return vectors of this width; the HashEmbedder
// produces them deterministically.
const Dim = 1536

// HashEmbedder is a deterministic, dependency-free Provider that derives a stable
// unit-norm vector from the text via SHA-256 expansion. It calls no external API,
// so it lets the worker and tests exercise the full chunk→embed→store pipeline
// without EXT-003. It is NOT a semantic embedding and must not be used for real
// retrieval quality — only for local development and tests.
type HashEmbedder struct {
	dim int
}

// NewHashEmbedder builds a HashEmbedder of the default Dim.
func NewHashEmbedder() *HashEmbedder { return &HashEmbedder{dim: Dim} }

// Embed returns one deterministic vector per input text.
func (h *HashEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = h.vector(t)
	}
	return out, nil
}

func (h *HashEmbedder) vector(text string) []float32 {
	vec := make([]float32, h.dim)
	var sum float64
	seed := sha256.Sum256([]byte(text))
	var counter uint64
	for i := 0; i < h.dim; i++ {
		// Expand the seed by hashing seed||counter for each 8-float block.
		if i%8 == 0 {
			buf := make([]byte, len(seed)+8)
			copy(buf, seed[:])
			binary.LittleEndian.PutUint64(buf[len(seed):], counter)
			block := sha256.Sum256(buf)
			seed = block
			counter++
		}
		bits := binary.LittleEndian.Uint32(blockBytes(seed, i%8))
		// Map to [-1,1).
		v := float64(bits)/float64(math.MaxUint32)*2 - 1
		vec[i] = float32(v)
		sum += v * v
	}
	norm := math.Sqrt(sum)
	if norm > 0 {
		for i := range vec {
			vec[i] = float32(float64(vec[i]) / norm)
		}
	}
	return vec
}

// blockBytes returns 4 bytes from the 32-byte hash for sub-index j in [0,8).
func blockBytes(h [32]byte, j int) []byte {
	off := (j * 4) % 32
	return h[off : off+4]
}
