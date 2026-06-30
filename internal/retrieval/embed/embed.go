// Package embed is the CTX-003 query-embedding seam (part of COMP-018). It embeds
// a natural-language question into the same vector space as the indexed chunks so
// the Hybrid Search Engine can run a pgvector ANN query against them.
//
// Bounded-context isolation (NFR-007, ADR-0007): CTX-003 must not import the
// CTX-002 ingestion packages. It therefore defines its OWN embedding client port
// and adapters here rather than reusing internal/ingestion/embed. The REST adapter
// targets the same EXT-003 OpenAI-compatible embeddings API; the deterministic
// hash adapter reproduces the ingestion hash embedder bit-for-bit so a development
// deployment without EXT-003 still returns comparable query/chunk vectors.
package embed

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// Dim is the embedding dimensionality the pipeline persists (pgvector vector(Dim),
// ADR-0013). It MUST match internal/ingestion/embed.Dim and the vector(1536)
// column width in migration 0005_chunks.up.sql. A query vector of a different
// width cannot be compared against the stored chunk embeddings.
const Dim = 1536

// Client is the query-embedding port (the EXT-003 seam for retrieval). It returns
// a single vector for one question text; a non-nil error means the query could
// not be embedded and retrieval must fail rather than proceed with a bad vector.
type Client interface {
	EmbedQuery(ctx context.Context, text string) ([]float32, error)
}

// UnavailableError is returned by the REST client when the embedding provider
// responds with a 5xx HTTP status, indicating a transient upstream condition
// rather than a programming error. Callers (e.g. the HTTP handler) should map
// this to 503 Service Unavailable so clients know the error is transient and
// retryable, rather than treating it as a 500 server bug.
type UnavailableError struct {
	// Status is the HTTP status code returned by the embedding provider.
	Status int
	// Body is the truncated response body for diagnostics. Never forwarded to
	// clients verbatim; logged at the infrastructure layer.
	Body string
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("embed: provider unavailable (status %d): %s", e.Status, strings.TrimSpace(e.Body))
}

// RESTClient is the EXT-003 adapter over an OpenAI-compatible embeddings HTTP API:
// POST {model, input:[text]} -> {data:[{embedding:[...]}]}. It is a thin,
// single-text client with a bounded round-trip timeout (resilience §3).
type RESTClient struct {
	endpoint string
	apiKey   string
	model    string
	client   *http.Client
}

// RESTOptions configures the REST query-embedding adapter.
type RESTOptions struct {
	// Endpoint is the full embeddings URL (e.g. https://api.openai.com/v1/embeddings).
	Endpoint string
	// APIKey is sent as a Bearer token when non-empty. Never logged.
	APIKey string
	// Model is the embedding model identifier; it must match the model the chunks
	// were embedded with for the vectors to be comparable.
	Model string
	// Timeout bounds the HTTP round trip. Defaults to 10s when <= 0 so a slow
	// provider cannot blow the NFR-003 retrieval budget.
	Timeout time.Duration
	// Client is an optional custom HTTP client (tests inject one); a default is
	// built when nil.
	Client *http.Client
}

// NewRESTClient builds a REST query-embedding client. It errors when the endpoint
// or model is missing.
func NewRESTClient(opts RESTOptions) (*RESTClient, error) {
	if opts.Endpoint == "" {
		return nil, fmt.Errorf("embed: REST endpoint is required")
	}
	if opts.Model == "" {
		return nil, fmt.Errorf("embed: REST model is required")
	}
	client := opts.Client
	if client == nil {
		timeout := opts.Timeout
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		client = &http.Client{Timeout: timeout}
	}
	return &RESTClient{
		endpoint: opts.Endpoint,
		apiKey:   opts.APIKey,
		model:    opts.Model,
		client:   client,
	}, nil
}

type embedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
}

// EmbedQuery embeds one question text and returns its vector. The ctx deadline is
// honoured: a cancelled or timed-out request aborts the HTTP call.
func (c *RESTClient) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("embed: query text is empty")
	}
	body, err := json.Marshal(embedRequest{Model: c.model, Input: []string{text}})
	if err != nil {
		return nil, fmt.Errorf("embed: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("embed: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed: http call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		// 5xx responses indicate a transient upstream condition (EXT-003): surface a
		// typed error so the HTTP handler can map to 503 rather than 500.
		if resp.StatusCode >= 500 {
			return nil, &UnavailableError{Status: resp.StatusCode, Body: string(respBody)}
		}
		return nil, fmt.Errorf("embed: provider status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed embedResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("embed: decode response: %w", err)
	}
	if len(parsed.Data) != 1 {
		return nil, fmt.Errorf("embed: response has %d embeddings for 1 input", len(parsed.Data))
	}
	vec := parsed.Data[0].Embedding
	if len(vec) != Dim {
		return nil, fmt.Errorf("embed: provider returned dim=%d but the schema requires %d", len(vec), Dim)
	}
	return vec, nil
}

// HashClient is a deterministic, dependency-free query-embedding client. It
// reproduces internal/ingestion/embed.HashEmbedder bit-for-bit (same SHA-256
// expansion, same unit-norm) so that, in a development deployment where chunks
// were embedded with the ingestion hash embedder, a query embeds into the same
// space and ANN search returns sensible neighbours. It is NOT a semantic embedder
// and must not back production retrieval.
type HashClient struct{ dim int }

// NewHashClient builds a HashClient of the default Dim.
func NewHashClient() *HashClient { return &HashClient{dim: Dim} }

// EmbedQuery returns the deterministic unit-norm vector for text.
func (h *HashClient) EmbedQuery(_ context.Context, text string) ([]float32, error) {
	return h.vector(text), nil
}

func (h *HashClient) vector(text string) []float32 {
	vec := make([]float32, h.dim)
	var sum float64
	seed := sha256.Sum256([]byte(text))
	var counter uint64
	for i := 0; i < h.dim; i++ {
		if i%8 == 0 {
			buf := make([]byte, len(seed)+8)
			copy(buf, seed[:])
			binary.LittleEndian.PutUint64(buf[len(seed):], counter)
			block := sha256.Sum256(buf)
			seed = block
			counter++
		}
		bits := binary.LittleEndian.Uint32(blockBytes(seed, i%8))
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

func blockBytes(h [32]byte, j int) []byte {
	off := (j * 4) % 32
	return h[off : off+4]
}
