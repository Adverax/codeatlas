package generation

import (
	"context"
	"fmt"
	"strings"
)

// Provider is the EXT-002 LLM port (the anti-corruption boundary). An adapter
// (OpenAI/Anthropic-compatible REST) implements it; unit tests use a fake. It
// returns a single completion for a chat-style request. A nil error means the call
// succeeded; a *UnavailableError signals a transient upstream outage that the
// caller maps to 503.
type Provider interface {
	Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error)
}

// Role is a chat message role.
type Role string

const (
	// RoleSystem carries the grounding/format instruction.
	RoleSystem Role = "system"
	// RoleUser carries the question and assembled context.
	RoleUser Role = "user"
	// RoleAssistant carries prior assistant turns (conversation context).
	RoleAssistant Role = "assistant"
)

// Message is one chat message.
type Message struct {
	Role    Role
	Content string
}

// CompletionRequest is one LLM completion request.
type CompletionRequest struct {
	Model       string
	Messages    []Message
	MaxTokens   int
	Temperature float64
}

// CompletionResponse is the LLM's reply plus token accounting for telemetry.
type CompletionResponse struct {
	Content          string
	Model            string
	PromptTokens     int
	CompletionTokens int
}

// TotalTokens is the prompt+completion token count.
func (r CompletionResponse) TotalTokens() int { return r.PromptTokens + r.CompletionTokens }

// UnavailableError is returned when the LLM provider responds with a 5xx status or
// the request cannot be completed for a transient reason. The HTTP boundary maps
// it to 503 llm_unavailable (AC-018); no AnswerGenerated is emitted.
type UnavailableError struct {
	// Status is the provider HTTP status (0 when the failure was not an HTTP
	// response, e.g. a dial timeout exhausted across retries).
	Status int
	// Body is a truncated provider body for diagnostics. Never forwarded verbatim
	// to API clients.
	Body string
}

func (e *UnavailableError) Error() string {
	if e.Status == 0 {
		return "generation: llm provider unavailable: " + strings.TrimSpace(e.Body)
	}
	return fmt.Sprintf("generation: llm provider unavailable (status %d): %s", e.Status, strings.TrimSpace(e.Body))
}
