package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// RESTProvider is the EXT-003 adapter over an OpenAI-compatible embeddings HTTP
// API: POST {model, input:[...]} → {data:[{embedding:[...]}]}. It is a thin,
// single-batch client; batching, concurrency and retries are owned by Generator.
type RESTProvider struct {
	endpoint string
	apiKey   string
	model    string
	client   *http.Client
}

// RESTOptions configures the REST adapter.
type RESTOptions struct {
	// Endpoint is the full embeddings URL (e.g. https://api.openai.com/v1/embeddings).
	Endpoint string
	// APIKey is sent as a Bearer token when non-empty. Never logged.
	APIKey string
	// Model is the embedding model identifier.
	Model string
	// Timeout bounds the HTTP round trip (the Generator also applies a call timeout).
	Timeout time.Duration
	// Client is an optional custom HTTP client (tests inject one); a default is
	// built when nil.
	Client *http.Client
}

// NewRESTProvider builds a REST embedding provider. It returns an error when the
// endpoint or model is missing.
func NewRESTProvider(opts RESTOptions) (*RESTProvider, error) {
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
			timeout = 30 * time.Second
		}
		client = &http.Client{Timeout: timeout}
	}
	return &RESTProvider{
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

// Embed sends one batch to the embeddings API and returns the vectors in input
// order. A 4xx response is wrapped in *NonRetryableError so the Generator does not
// retry it; 5xx and transport errors are returned plain (retryable).
func (p *RESTProvider) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(embedRequest{Model: p.model, Input: texts})
	if err != nil {
		return nil, &NonRetryableError{Err: fmt.Errorf("embed: marshal request: %w", err)}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, &NonRetryableError{Err: fmt.Errorf("embed: build request: %w", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed: http call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("embed: provider status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return nil, &NonRetryableError{Err: err}
		}
		return nil, err // 429 and 5xx are retryable
	}

	var parsed embedResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("embed: decode response: %w", err)
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("embed: response has %d embeddings for %d inputs", len(parsed.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	for _, d := range parsed.Data {
		if d.Index < 0 || d.Index >= len(out) {
			return nil, fmt.Errorf("embed: response index %d out of range", d.Index)
		}
		out[d.Index] = d.Embedding
	}
	for i, v := range out {
		if len(v) == 0 {
			return nil, fmt.Errorf("embed: missing embedding at index %d", i)
		}
	}
	return out, nil
}
