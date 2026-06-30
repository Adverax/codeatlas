package generation

import (
	"context"
	"fmt"
	"time"

	"github.com/adverax/codeatlas/internal/platform/secretmask"
	"github.com/adverax/codeatlas/internal/retrieval/query"
)

// insufficientText is the explicit INV-010 / FR-008 response: when evidence is
// below threshold the system states it cannot confirm an answer rather than
// fabricating. It deliberately contains both "insufficient evidence" and "cannot
// confirm" so either phrasing satisfies the contract (AC-023/AC-024).
const insufficientText = "I cannot confirm an answer to this question from the indexed sources: " +
	"the retrieved evidence is insufficient. No file paths, symbols, or architectural " +
	"claims are asserted, to avoid fabrication."

// Masker is the redaction port (ADR-0017). *secretmask.Masker satisfies it; a nil
// Masker disables masking (the mask policy then degrades to no redaction, which the
// constructor forbids by defaulting to the shared masker).
type Masker interface {
	Mask(text string) (string, []secretmask.Finding)
}

// Options configure the generator.
type Options struct {
	// Model is the LLM model identifier sent on each request (telemetry + routing).
	Model string
	// MaxTokens bounds the completion length. Defaults to 1024.
	MaxTokens int
	// Temperature controls sampling. Defaults to 0 (deterministic, grounded).
	Temperature float64
	// PromptCostPer1K and CompletionCostPer1K price the call in USD per 1000 tokens
	// for the cost_usd telemetry field (AC-072). Zero leaves cost at 0.
	PromptCostPer1K     float64
	CompletionCostPer1K float64
	// Budget is a FALLBACK deadline for the generation sub-path (policy resolve +
	// mask + LLM call + retries + backoff) applied ONLY when the caller's ctx carries
	// no deadline (e.g. a direct unit-test call). In production the query service sets
	// the single NFR-002 deadline at the SubmitQuestion entry (covering
	// retrieve+assemble+generate) and the generator inherits it WITHOUT re-wrapping,
	// so the budget is not double-shortened. The provider caps each attempt at
	// min(callTimeout, remaining) under whichever deadline is in force. Defaults to
	// 10s.
	Budget time.Duration
}

func (o Options) normalized() Options {
	if o.MaxTokens <= 0 {
		o.MaxTokens = 1024
	}
	if o.Model == "" {
		o.Model = "gpt-4o-mini"
	}
	if o.Budget <= 0 {
		o.Budget = 10 * time.Second
	}
	return o
}

// Generator is the COMP-021 Answer Generator. It implements query.Generator: the
// query service calls Generate after assembling the context. It is safe for
// concurrent use.
type Generator struct {
	provider Provider
	policy   PolicyProvider
	masker   Masker
	tel      Telemetry
	opts     Options
}

// New builds a Generator. provider is required. policy may be nil (every project
// resolves to PolicyAllow). masker may be nil (the shared platform masker is used).
// tel may be nil (a no-op is used).
func New(provider Provider, policy PolicyProvider, masker Masker, tel Telemetry, opts Options) (*Generator, error) {
	if provider == nil {
		return nil, fmt.Errorf("generation: llm provider is required")
	}
	if policy == nil {
		policy = staticPolicy{p: PolicyAllow}
	}
	if masker == nil {
		masker = secretmask.New()
	}
	if tel == nil {
		tel = noopTelemetry{}
	}
	return &Generator{
		provider: provider,
		policy:   policy,
		masker:   masker,
		tel:      tel,
		opts:     opts.normalized(),
	}, nil
}

// Generate produces a grounded, cited answer for the assembled context. It is the
// single EXT-002 enforcement point:
//
//   - insufficient evidence (INV-010) short-circuits to an explicit "cannot
//     confirm" answer with NO LLM call and NO fabrication;
//   - deny_external_llm (ADR-0017) short-circuits to a PolicyDeniedError with NO
//     LLM call;
//   - mask_sensitive_data redacts the prompt through the shared masker before the
//     call so no secret value reaches EXT-002;
//   - the model output is parsed into Facts/Reasoning/Assumptions and every Fact is
//     re-grounded against the retrieved chunks (INV-009): an answer with no
//     resolvable citation is downgraded to the insufficient-evidence response
//     rather than emitted as a confident answer.
func (g *Generator) Generate(ctx context.Context, in query.GenerateInput) (query.Answer, error) {
	// NFR-002: the WHOLE answer path is bounded by a single deadline. In production
	// the query service sets it at the SubmitQuestion entry (covering
	// retrieve+assemble+generate); here we INHERIT it without re-wrapping so the
	// budget is not double-shortened. Only when the caller supplied no deadline (e.g.
	// a direct unit-test call) do we apply the configured Budget as a fallback bound.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, g.opts.Budget)
		defer cancel()
	}
	// genStart is the fallback start for the end-to-end answer latency when the
	// caller did not stamp GenerateInput.StartedAt (e.g. unit tests). When it is
	// set (the query service stamps it before retrieval), the reported latency
	// spans retrieve+assemble+generate (the real NFR-002 p95 metric).
	genStart := time.Now()

	// INV-010: never call the LLM when the read path already deemed evidence
	// insufficient (or nothing was retrieved). Stating insufficiency is deterministic
	// and cannot hallucinate.
	if in.InsufficientEvidence || len(in.Context.Chunks) == 0 {
		return insufficientAnswer(), nil
	}

	// FR-020 / ADR-0017: resolve and enforce the project's LLM data policy BEFORE any
	// EXT-002 call.
	policy, err := g.policy.LLMDataPolicy(ctx, in.ProjectID)
	if err != nil {
		return query.Answer{}, fmt.Errorf("generation: resolve llm data policy: %w", err)
	}
	if policy == PolicyDeny {
		return query.Answer{}, &PolicyDeniedError{ProjectID: in.ProjectID}
	}

	system, conversation, user := buildMessages(in)
	if policy == PolicyMask {
		// Redact secrets from the assembled prompt (user content + any prior
		// conversation text) so no sensitive value reaches EXT-002 (NFR-005).
		user, _ = g.masker.Mask(user)
		for i := range conversation {
			conversation[i].Content, _ = g.masker.Mask(conversation[i].Content)
		}
	}

	messages := make([]Message, 0, len(conversation)+2)
	messages = append(messages, Message{Role: RoleSystem, Content: system})
	messages = append(messages, conversation...)
	messages = append(messages, Message{Role: RoleUser, Content: user})

	g.tel.LLMCall(ctx, in.ProjectID, g.opts.Model, g.opts.MaxTokens, g.opts.Temperature, len(user))

	start := time.Now()
	resp, err := g.provider.Complete(ctx, CompletionRequest{
		Model:       g.opts.Model,
		Messages:    messages,
		MaxTokens:   g.opts.MaxTokens,
		Temperature: g.opts.Temperature,
	})
	if err != nil {
		// A transient provider outage (UnavailableError) propagates unchanged so the
		// HTTP boundary maps it to 503 llm_unavailable; no AnswerGenerated is emitted.
		return query.Answer{}, err
	}
	llmLatency := time.Since(start)

	parsed, perr := parseLLMAnswer(resp.Content)
	if perr != nil {
		// The model returned unparseable output: rather than surface raw text that
		// may contain unsourced claims, downgrade to the insufficient-evidence
		// response (no fabrication leaves the system).
		return insufficientAnswer(), nil
	}

	answer := g.assemble(in, parsed, resp)
	// INV-009: a confident answer must carry >=1 citation. If grounding could not be
	// established, downgrade to insufficient evidence instead of emitting it.
	if len(answer.Citations) == 0 {
		return insufficientAnswer(), nil
	}

	cost := tokenCost(resp.PromptTokens, resp.CompletionTokens, g.opts)
	answer.Model = resp.Model
	answer.TokenCount = resp.TotalTokens()
	answer.CostUSD = cost
	// End-to-end answer latency (NFR-002 p95 metric): the full retrieve+assemble+
	// generate span when the query service stamped StartedAt, else the generate
	// span. Never zero on a successful answer.
	answerLatency := time.Since(genStart)
	if !in.StartedAt.IsZero() {
		answerLatency = time.Since(in.StartedAt)
	}
	g.tel.AnswerGenerated(ctx, in.ProjectID, in.QuestionID, resp.Model, llmLatency, answerLatency, resp.TotalTokens(), cost)
	return answer, nil
}

// assemble maps the parsed LLM output back onto the retrieved chunks, enforcing
// that every Fact is grounded (INV-009/INV-010): a fact whose cited chunk numbers
// do not resolve to a retrieved chunk is dropped, and only resolvable citations are
// kept. Reasoning and assumptions are carried through verbatim.
func (g *Generator) assemble(in query.GenerateInput, parsed llmAnswer, _ CompletionResponse) query.Answer {
	chunks := in.Context.Chunks
	// chunkIndex maps a chunk id to its 1-based display number for citation markers.
	chunkIndex := make(map[string]int, len(chunks))
	for i, c := range chunks {
		chunkIndex[c.ChunkID] = i + 1
	}

	var facts []query.Fact
	seen := make(map[string]bool)
	var citations []query.Citation
	for _, f := range parsed.Facts {
		var fcites []query.Citation
		for _, n := range f.Citations {
			if n < 1 || n > len(chunks) {
				continue // out-of-range index: not grounded, ignore
			}
			c := toCitation(chunks[n-1])
			fcites = append(fcites, c)
			if !seen[c.ChunkID] {
				seen[c.ChunkID] = true
				citations = append(citations, c)
			}
		}
		if len(fcites) == 0 {
			// INV-010: an unsourced claim may not appear in the Facts section.
			continue
		}
		facts = append(facts, query.Fact{Statement: f.Statement, Citations: fcites})
	}

	return query.Answer{
		Text:        renderText(facts, parsed.Reasoning, parsed.Assumptions, chunkIndex),
		Facts:       facts,
		Reasoning:   parsed.Reasoning,
		Assumptions: parsed.Assumptions,
		Citations:   citations,
	}
}

// insufficientAnswer is the explicit FR-008 response with no citations and no LLM
// telemetry.
func insufficientAnswer() query.Answer {
	return query.Answer{
		Text:                 insufficientText,
		InsufficientEvidence: true,
	}
}

// tokenCost prices a call in USD from the per-1K-token rates.
func tokenCost(promptTokens, completionTokens int, opts Options) float64 {
	return float64(promptTokens)/1000*opts.PromptCostPer1K +
		float64(completionTokens)/1000*opts.CompletionCostPer1K
}
