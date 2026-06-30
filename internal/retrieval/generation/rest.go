package generation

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

// RESTProvider is the EXT-002 adapter over an OpenAI/Anthropic-compatible chat
// completions HTTP API:
//
//	POST {model, messages:[{role,content}], max_tokens, temperature}
//	  -> {choices:[{message:{content}}], usage:{prompt_tokens, completion_tokens}}
//
// It is resilient (forge:engineering-standards §3): every attempt runs under a
// bounded per-call timeout, and transient failures (5xx or transport error) are
// retried up to MaxRetries with exponential backoff. A non-transient 4xx fails
// fast. Exhausting retries yields a *UnavailableError so the caller maps to 503.
type RESTProvider struct {
	endpoint    string
	apiKey      string
	model       string
	maxRetries  int
	backoff     time.Duration
	callTimeout time.Duration
	client      *http.Client
}

// RESTOptions configures the REST LLM adapter.
type RESTOptions struct {
	// Endpoint is the full chat-completions URL.
	Endpoint string
	// APIKey is sent as a Bearer token when non-empty. Never logged.
	APIKey string
	// Model is the LLM model identifier.
	Model string
	// Timeout caps a SINGLE attempt's HTTP round trip at min(Timeout, remaining),
	// where remaining is the time left until the overall ctx deadline (the NFR-002
	// answer budget set on the answer path). A healthy attempt gets the full Timeout;
	// retries simply stop once the deadline is near. Defaults to 10s when <= 0.
	Timeout time.Duration
	// MaxRetries is the number of additional attempts after a transient failure.
	// Defaults to 2 (3 attempts total). The retries plus their backoff stay within
	// the overall request deadline carried on ctx.
	MaxRetries int
	// Backoff is the base exponential-backoff delay between attempts. Defaults to
	// 100ms.
	Backoff time.Duration
	// Client is an optional custom HTTP client (tests inject one). When set, its own
	// timeout governs and Timeout is used only for the backoff budget check.
	Client *http.Client
}

// NewRESTProvider builds a REST LLM provider. It errors when the endpoint or model
// is missing.
func NewRESTProvider(opts RESTOptions) (*RESTProvider, error) {
	if opts.Endpoint == "" {
		return nil, fmt.Errorf("generation: REST endpoint is required")
	}
	if opts.Model == "" {
		return nil, fmt.Errorf("generation: REST model is required")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	maxRetries := opts.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	if opts.MaxRetries == 0 {
		maxRetries = 2
	}
	backoff := opts.Backoff
	if backoff <= 0 {
		backoff = 100 * time.Millisecond
	}
	return &RESTProvider{
		endpoint:    opts.Endpoint,
		apiKey:      opts.APIKey,
		model:       opts.Model,
		maxRetries:  maxRetries,
		backoff:     backoff,
		callTimeout: timeout,
		client:      client,
	}, nil
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Temperature float64       `json:"temperature"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// Complete calls the chat-completions API with bounded retries and backoff. The
// model on the request overrides the adapter default when set.
func (p *RESTProvider) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	model := req.Model
	if model == "" {
		model = p.model
	}
	msgs := make([]chatMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		msgs = append(msgs, chatMessage{Role: string(m.Role), Content: m.Content})
	}
	body, err := json.Marshal(chatRequest{
		Model:       model,
		Messages:    msgs,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
	})
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("generation: marshal request: %w", err)
	}

	var lastErr error
	attempts := p.maxRetries + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			// Exponential backoff, honouring the caller deadline so retries never
			// blow the overall request budget (NFR-002).
			delay := p.backoff << (attempt - 1)
			select {
			case <-ctx.Done():
				return CompletionResponse{}, unavailableFrom(lastErr, ctx.Err())
			case <-time.After(delay):
			}
		}

		// NFR-002: stop once the overall deadline (set by the generator) is reached
		// so retries cannot push total wall-clock past the budget.
		if err := ctx.Err(); err != nil {
			return CompletionResponse{}, unavailableFrom(lastErr, err)
		}

		// Bound this attempt to min(callTimeout, remaining budget): a single healthy
		// attempt gets the FULL per-call timeout (it is not pre-divided across
		// retries), so a normal slow-but-valid completion inside the overall budget is
		// not aborted. The ctx.Err() check above plus the backoff wait already keep the
		// TOTAL wall-clock within the budget — retries simply stop once the deadline is
		// near (NFR-002/AC-016).
		attemptCtx, cancel := context.WithTimeout(ctx, p.attemptTimeout(ctx))
		resp, transient, err := p.doOnce(attemptCtx, model, body)
		cancel()
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !transient {
			return CompletionResponse{}, err
		}
	}
	// All attempts exhausted on transient failures.
	if ue, ok := lastErr.(*UnavailableError); ok {
		return CompletionResponse{}, ue
	}
	return CompletionResponse{}, &UnavailableError{Body: lastErr.Error()}
}

// attemptTimeout returns the deadline to apply to a single attempt: the configured
// per-attempt callTimeout, capped only by the time remaining until the overall ctx
// deadline (NFR-002). It is NOT divided across the remaining attempts, so a healthy
// slow call gets the full callTimeout (or whatever budget remains) instead of being
// truncated at budget/attempts; the caller's pre-attempt ctx.Err() check and the
// inter-attempt backoff keep the TOTAL within the overall budget. When ctx has no
// deadline the configured callTimeout governs unchanged.
func (p *RESTProvider) attemptTimeout(ctx context.Context) time.Duration {
	timeout := p.callTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dl, ok := ctx.Deadline()
	if !ok {
		return timeout
	}
	remaining := time.Until(dl)
	if remaining < timeout {
		return remaining
	}
	return timeout
}

// unavailableFrom maps an exhausted/aborted retry loop onto a *UnavailableError,
// preferring the last provider error's detail and falling back to the context
// cause (deadline/cancel).
func unavailableFrom(lastErr, ctxErr error) *UnavailableError {
	if ue, ok := lastErr.(*UnavailableError); ok {
		return ue
	}
	if lastErr != nil {
		return &UnavailableError{Body: lastErr.Error()}
	}
	return &UnavailableError{Body: ctxErr.Error()}
}

// doOnce performs a single attempt. The second return reports whether the failure
// is transient (and therefore retryable).
func (p *RESTProvider) doOnce(ctx context.Context, model string, body []byte) (CompletionResponse, bool, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return CompletionResponse{}, false, fmt.Errorf("generation: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		// A transport error (timeout, connection reset) is transient and retryable.
		return CompletionResponse{}, true, &UnavailableError{Body: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			// 5xx / 429 are transient upstream conditions: retryable, mapped to 503.
			return CompletionResponse{}, true, &UnavailableError{Status: resp.StatusCode, Body: string(respBody)}
		}
		// 4xx (other than 429) is a non-transient client error: fail fast.
		return CompletionResponse{}, false, fmt.Errorf("generation: provider status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed chatResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return CompletionResponse{}, false, fmt.Errorf("generation: decode response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return CompletionResponse{}, false, fmt.Errorf("generation: provider returned no choices")
	}
	return CompletionResponse{
		Content:          parsed.Choices[0].Message.Content,
		Model:            model,
		PromptTokens:     parsed.Usage.PromptTokens,
		CompletionTokens: parsed.Usage.CompletionTokens,
	}, false, nil
}
