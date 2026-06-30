package rerank

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// RESTReranker is the EXT-004 adapter over a Cohere/Jina-compatible cross-encoder
// rerank HTTP API:
//
//	POST {model, query, documents:[text...], top_n}
//	  -> {results:[{index, relevance_score}, ...]}
//
// It is resilient (forge:engineering-standards §3): every attempt runs under a
// bounded per-call timeout, and transient failures (5xx / 429 / transport error) are
// retried up to MaxRetries with exponential backoff, honouring the caller deadline
// (the NFR-004 budget set by the Stage). A non-transient 4xx fails fast. Any returned
// error makes the Stage fall back to the raw hybrid order (ADR-0004, AC-035), so this
// adapter never needs to fabricate a result.
type RESTReranker struct {
	endpoint    string
	apiKey      string
	model       string
	maxRetries  int
	backoff     time.Duration
	callTimeout time.Duration
	client      *http.Client
}

// RESTOptions configures the EXT-004 rerank adapter.
type RESTOptions struct {
	// Endpoint is the full rerank URL. Required.
	Endpoint string
	// APIKey is sent as a Bearer token when non-empty. Never logged.
	APIKey string
	// Model is the reranker model identifier.
	Model string
	// Timeout caps a SINGLE HTTP attempt at min(Timeout, remaining budget). Defaults
	// to 2s when <= 0 (NFR-004).
	Timeout time.Duration
	// MaxRetries is the number of additional attempts after a transient failure.
	// Defaults to 1. Retries plus backoff stay within the overall ctx deadline.
	MaxRetries int
	// Backoff is the base exponential-backoff delay between attempts. Defaults to 50ms
	// (kept small so retries fit the 2s budget).
	Backoff time.Duration
	// Client is an optional custom HTTP client (tests inject one).
	Client *http.Client
}

// NewRESTReranker builds an EXT-004 rerank adapter. It errors when the endpoint or
// model is missing.
func NewRESTReranker(opts RESTOptions) (*RESTReranker, error) {
	if opts.Endpoint == "" {
		return nil, fmt.Errorf("rerank: REST endpoint is required")
	}
	if opts.Model == "" {
		return nil, fmt.Errorf("rerank: REST model is required")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	maxRetries := opts.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	backoff := opts.Backoff
	if backoff <= 0 {
		backoff = 50 * time.Millisecond
	}
	return &RESTReranker{
		endpoint:    opts.Endpoint,
		apiKey:      opts.APIKey,
		model:       opts.Model,
		maxRetries:  maxRetries,
		backoff:     backoff,
		callTimeout: timeout,
		client:      client,
	}, nil
}

// UnavailableError is returned when EXT-004 is transiently unavailable (5xx / 429 /
// transport error) after retries are exhausted. The Stage treats it like any error:
// fall back to the raw hybrid order (AC-035). Kept as a typed error so callers/tests
// can distinguish a transient provider outage from a programming error.
type UnavailableError struct {
	Status int
	Body   string
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("rerank: provider unavailable (status %d): %s", e.Status, strings.TrimSpace(e.Body))
}

type rerankRequest struct {
	Model     string   `json:"model"`
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
	TopN      int      `json:"top_n"`
}

type rerankResponse struct {
	Results []struct {
		Index          int     `json:"index"`
		RelevanceScore float64 `json:"relevance_score"`
	} `json:"results"`
}

// Rerank sends the candidate documents to EXT-004 and returns the candidates
// re-ordered by descending relevance score. Candidates the provider omits from its
// results are appended after the scored ones in their original hybrid order, so the
// returned slice is always a complete re-ordering of req.Candidates.
func (p *RESTReranker) Rerank(ctx context.Context, req Request) ([]search.ChunkHit, error) {
	if len(req.Candidates) == 0 {
		return req.Candidates, nil
	}

	docs := make([]string, len(req.Candidates))
	for i, h := range req.Candidates {
		docs[i] = documentText(h)
	}
	body, err := json.Marshal(rerankRequest{
		Model:     p.model,
		Query:     req.Question,
		Documents: docs,
		TopN:      len(docs),
	})
	if err != nil {
		return nil, fmt.Errorf("rerank: marshal request: %w", err)
	}

	var lastErr error
	attempts := p.maxRetries + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			delay := p.backoff << (attempt - 1)
			select {
			case <-ctx.Done():
				return nil, unavailableFrom(lastErr, ctx.Err())
			case <-time.After(delay):
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, unavailableFrom(lastErr, err)
		}

		attemptCtx, cancel := context.WithTimeout(ctx, p.attemptTimeout(ctx))
		results, transient, err := p.doOnce(attemptCtx, body)
		cancel()
		if err == nil {
			return reorder(req.Candidates, results), nil
		}
		lastErr = err
		if !transient {
			return nil, err
		}
	}
	return nil, unavailableFrom(lastErr, nil)
}

// scoredIndex is one EXT-004 result: the candidate index and its relevance score.
type scoredIndex struct {
	index int
	score float64
}

// doOnce performs a single attempt. The second return reports whether the failure is
// transient (and therefore retryable).
func (p *RESTReranker) doOnce(ctx context.Context, body []byte) ([]scoredIndex, bool, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("rerank: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		// Transport error (timeout, connection refused/reset) is transient & retryable.
		return nil, true, &UnavailableError{Body: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			return nil, true, &UnavailableError{Status: resp.StatusCode, Body: string(respBody)}
		}
		return nil, false, fmt.Errorf("rerank: provider status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed rerankResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, false, fmt.Errorf("rerank: decode response: %w", err)
	}
	out := make([]scoredIndex, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		out = append(out, scoredIndex{index: r.Index, score: r.RelevanceScore})
	}
	return out, false, nil
}

// reorder maps EXT-004's scored indices back onto the candidate hits, ordered by
// descending relevance. Out-of-range or duplicate indices are ignored; any candidate
// the provider did not score is appended afterwards in its original hybrid order so
// the result is a complete permutation of candidates (no chunk dropped).
func reorder(candidates []search.ChunkHit, scored []scoredIndex) []search.ChunkHit {
	sort.SliceStable(scored, func(i, j int) bool { return scored[i].score > scored[j].score })

	out := make([]search.ChunkHit, 0, len(candidates))
	seen := make([]bool, len(candidates))
	for _, s := range scored {
		if s.index < 0 || s.index >= len(candidates) || seen[s.index] {
			continue
		}
		seen[s.index] = true
		out = append(out, candidates[s.index])
	}
	for i, used := range seen {
		if !used {
			out = append(out, candidates[i])
		}
	}
	return out
}

// documentText composes the text sent to EXT-004 for one chunk. Beyond the content it
// surfaces the available metadata signals (file path / type, enclosing symbol) so the
// cross-encoder can weigh file type and symbol relevance (FR-012), not just content.
func documentText(h search.ChunkHit) string {
	var b strings.Builder
	if h.FilePath != "" {
		b.WriteString("File: ")
		b.WriteString(h.FilePath)
		b.WriteByte('\n')
	}
	if h.SymbolName != "" {
		b.WriteString("Symbol: ")
		b.WriteString(h.SymbolName)
		b.WriteByte('\n')
	}
	if h.Language != "" {
		b.WriteString("Language: ")
		b.WriteString(h.Language)
		b.WriteByte('\n')
	}
	b.WriteString(h.Content)
	return b.String()
}

// attemptTimeout returns the deadline for a single attempt: the configured callTimeout
// capped by the time remaining until the overall ctx deadline (NFR-004).
func (p *RESTReranker) attemptTimeout(ctx context.Context) time.Duration {
	timeout := p.callTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	dl, ok := ctx.Deadline()
	if !ok {
		return timeout
	}
	if remaining := time.Until(dl); remaining < timeout {
		return remaining
	}
	return timeout
}

// unavailableFrom maps an exhausted/aborted retry loop onto a *UnavailableError,
// preferring the last provider error's detail and falling back to the context cause.
func unavailableFrom(lastErr, ctxErr error) error {
	if ue, ok := lastErr.(*UnavailableError); ok {
		return ue
	}
	if lastErr != nil {
		return &UnavailableError{Body: lastErr.Error()}
	}
	if ctxErr != nil {
		return &UnavailableError{Body: ctxErr.Error()}
	}
	return &UnavailableError{Body: "rerank: provider unavailable"}
}
