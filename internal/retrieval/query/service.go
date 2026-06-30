// Package query is the CTX-003 Query & Conversation Service (COMP-017, FR-023). It
// is the entry point for SubmitQuestion: it grounds a question against the
// session's short-term conversation context (AGG-004), drives the
// retrieve -> assemble pipeline (vector search + context assembly), and returns the
// retrieved chunks plus the token-budgeted context.
//
// Scope (CARD-006): this is the retrieval READ path. The actual LLM answer is
// CARD-007; the Generator port below is the seam where that plugs in. When no
// generator is configured the service stops at the assembled context.
package query

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/modes"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// Retriever is the search seam (COMP-018): embed the query and return ranked
// active-snapshot chunks. *search.Engine satisfies it.
type Retriever interface {
	Retrieve(ctx context.Context, req search.Request) ([]search.ChunkHit, error)
}

// Observer is the observability seam (COMP-030, ADR-0009). *collector.Collector
// satisfies it; tests pass a no-op. Importing internal/observability is the
// explicit NFR-007 carve-out.
type Observer interface {
	QuestionSubmitted(ctx context.Context, projectID, questionID string)
	RetrievalQuery(ctx context.Context, projectID string, latency time.Duration, results int)
	ContextAssembly(ctx context.Context, projectID string, tokens int)
}

// Reranker is the OPTIONAL reranking seam (CARD-009, COMP-019, ADR-0004). When set,
// the service calls Apply between retrieval and context assembly to reorder the
// hybrid hits by question relevance (EXT-004). Apply NEVER returns an error: the
// reranker ACL (internal/retrieval/rerank) owns graceful degradation — EXT-004
// absent, unreachable, or over the NFR-004 budget falls back to the raw FR-011
// hybrid order — so reranking can never fail a query (AC-035). It is nil in
// deployments without EXT-004 configured (the read path then uses the raw order).
type Reranker interface {
	Apply(ctx context.Context, projectID, question string, hits []search.ChunkHit) []search.ChunkHit
}

// Generator is the answer-generation seam (CARD-007, COMP-021). It consumes the
// assembled context and produces a cited answer, enforcing the AGG-004 invariants:
// INV-009 (an answered answer carries >=1 citation) and INV-010 (insufficient
// evidence is stated, never fabricated). It is implemented by
// internal/retrieval/generation and wired in at construction; when nil the service
// stops at the assembled context (CARD-006 read path).
type Generator interface {
	Generate(ctx context.Context, in GenerateInput) (Answer, error)
}

// GenerateInput is the generator input: the question, the token-budgeted assembled
// context, the prior conversation turns (for follow-up coherence), and the
// INV-010 insufficiency signal computed by the retrieval read path.
type GenerateInput struct {
	ProjectID            string
	QuestionID           string
	Question             string
	SnapshotID           string
	Context              assembly.AssembledContext
	Conversation         []Turn
	InsufficientEvidence bool
	// Mode is the answer mode (CARD-013): standard, risk analysis (FR-009), or
	// onboarding plan (FR-010). The generator uses it to select the system prompt;
	// the zero value is the standard grounded-answer prompt.
	Mode modes.Mode
	// StartedAt is the wall-clock moment the SubmitQuestion answer path began
	// (before retrieval). The generator uses it to report the end-to-end answer
	// latency (retrieve+assemble+generate) for the NFR-002 p95 metric. Zero when
	// unset (the generator then measures only its own span).
	StartedAt time.Time
}

// Citation is a COMP-023 citation record grounding a factual claim in a retrieved
// chunk (FR-006/FR-025): the file/line range, the enclosing symbol, and the
// snapshot/commit provenance the claim was drawn from.
type Citation struct {
	ChunkID    string
	FilePath   string
	StartLine  int
	EndLine    int
	SymbolName string
	Language   string
	SnapshotID string
	CommitHash string
}

// Fact is a single claim in the answer's Facts section. Per INV-010, no fact may
// appear without grounding: every Fact carries >=1 Citation.
type Fact struct {
	Statement string
	Citations []Citation
}

// Answer is the generated, grounded answer (FR-006/FR-007/FR-008). It separates
// Facts (directly evidenced, each cited), Reasoning (inferences over the facts),
// and Assumptions (unconfirmed statements made under insufficient data). Citations
// is the de-duplicated union of every fact's citations and is non-empty whenever
// InsufficientEvidence is false (INV-009).
type Answer struct {
	Text                 string
	Facts                []Fact
	Reasoning            []string
	Assumptions          []string
	Citations            []Citation
	InsufficientEvidence bool
	// Model, TokenCount and CostUSD are LLM telemetry surfaced for observability
	// (AC-072/AC-085). They are zero on the insufficient-evidence path (no call).
	Model      string
	TokenCount int
	CostUSD    float64
}

// noopObserver is used when no Observer is supplied.
type noopObserver struct{}

func (noopObserver) QuestionSubmitted(context.Context, string, string)          {}
func (noopObserver) RetrievalQuery(context.Context, string, time.Duration, int) {}
func (noopObserver) ContextAssembly(context.Context, string, int)               {}

// Options tune the service.
type Options struct {
	// TopK is the number of chunks retrieved per question (passed to the engine).
	TopK int
	// SufficiencyThreshold is the minimum top-chunk similarity below which the
	// retrieved evidence is deemed insufficient (INV-010 seam): the result flags
	// InsufficientEvidence so the generator (CARD-007) states "insufficient data"
	// rather than fabricating. Range [-1,1]; default 0.2.
	SufficiencyThreshold float64
	// MaxTurns is the conversation sliding-window size (FR-023).
	MaxTurns int
	// AnswerBudget bounds the WHOLE answer path (retrieve + assemble + generate,
	// including the LLM retries/backoff) with a single deadline set at SubmitQuestion
	// entry, so end-to-end wall-clock holds the NFR-002 p95 (<= 10s) regardless of the
	// embedding/LLM sub-timeouts. Only applied when a Generator is configured (the
	// read-path-only deployment is not answer-bounded). Defaults to 10s.
	AnswerBudget time.Duration
	// Reranker is the OPTIONAL reranking stage (CARD-009, ADR-0004). Nil disables
	// reranking (raw FR-011 hybrid order is used). It is wired in at construction;
	// passing a configured *rerank.Stage enables EXT-004 reranking with graceful
	// fallback. It does not participate in normalization.
	Reranker Reranker
}

func (o Options) normalized() Options {
	if o.TopK <= 0 {
		o.TopK = 20
	}
	if o.SufficiencyThreshold == 0 {
		o.SufficiencyThreshold = 0.2
	}
	if o.MaxTurns <= 0 {
		o.MaxTurns = DefaultMaxTurns
	}
	if o.AnswerBudget <= 0 {
		o.AnswerBudget = 10 * time.Second
	}
	return o
}

// Service orchestrates the retrieval read path. It is safe for concurrent use.
type Service struct {
	convs     Store
	retriever Retriever
	reranker  Reranker
	assembler *assembly.Assembler
	obs       Observer
	gen       Generator
	opts      Options
	// sessions serializes the load->mutate->save cycle per (project, session) so
	// two concurrent questions on the SAME session cannot lose a turn. Different
	// sessions still run fully in parallel.
	sessions *sessionLocks
}

// sessionLocks is a keyed mutex: one lock per active (project, session) key, with
// refcounted cleanup so the map cannot grow without bound.
type sessionLocks struct {
	mu    sync.Mutex
	locks map[string]*refLock
}

type refLock struct {
	mu  sync.Mutex
	ref int
}

func newSessionLocks() *sessionLocks { return &sessionLocks{locks: make(map[string]*refLock)} }

// acquire locks the per-key mutex and returns a release function. The keyed entry
// is created on demand and removed once no goroutine holds or waits on it.
func (s *sessionLocks) acquire(key string) func() {
	s.mu.Lock()
	l := s.locks[key]
	if l == nil {
		l = &refLock{}
		s.locks[key] = l
	}
	l.ref++
	s.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.mu.Lock()
		l.ref--
		if l.ref == 0 {
			delete(s.locks, key)
		}
		s.mu.Unlock()
	}
}

// NewService builds the Query & Conversation Service. convs, retriever and
// assembler are required; obs may be nil (a no-op is used); gen may be nil (the
// service stops at the assembled context — CARD-007 supplies the generator).
func NewService(convs Store, retriever Retriever, assembler *assembly.Assembler, obs Observer, gen Generator, opts Options) (*Service, error) {
	if convs == nil {
		return nil, fmt.Errorf("query: conversation store is required")
	}
	if retriever == nil {
		return nil, fmt.Errorf("query: retriever is required")
	}
	if assembler == nil {
		return nil, fmt.Errorf("query: assembler is required")
	}
	if obs == nil {
		obs = noopObserver{}
	}
	return &Service{
		convs:     convs,
		retriever: retriever,
		reranker:  opts.Reranker,
		assembler: assembler,
		obs:       obs,
		gen:       gen,
		opts:      opts.normalized(),
		sessions:  newSessionLocks(),
	}, nil
}

// SubmitQuestionInput is the request to SubmitQuestion (FR-023).
type SubmitQuestionInput struct {
	// ProjectID is the project to search; the caller must already be authorized
	// for it (FR-019, enforced at the HTTP boundary).
	ProjectID string
	// SessionID groups turns of one conversation. Empty starts a fresh session.
	SessionID string
	// Question is the natural-language question.
	Question string
	// SnapshotID optionally pins a snapshot; empty uses the project's active one.
	SnapshotID string
	// Mode optionally selects a specialized answer mode (CARD-013): ModeRisk
	// (FR-009) or ModeOnboarding (FR-010). When ModeStandard (the zero value) the
	// service classifies the question heuristically (modes.Classify) so an
	// unannotated risk/onboarding question still routes to the right mode.
	Mode modes.Mode
}

// SubmitQuestionResult is the retrieval read-path result.
type SubmitQuestionResult struct {
	// QuestionID identifies this turn.
	QuestionID string
	// SessionID echoes the (possibly newly created) session.
	SessionID string
	// ResolvedQuery is the follow-up-grounded text actually searched with.
	ResolvedQuery string
	// Mode is the answer mode that ran (CARD-013): the explicit input mode, or the
	// heuristically classified mode when the caller left it standard. Echoed so the
	// client knows whether risk/onboarding shaping was applied.
	Mode modes.Mode
	// Chunks are the ranked retrieved chunks.
	Chunks []search.ChunkHit
	// Context is the token-budgeted assembled context (FR-013).
	Context assembly.AssembledContext
	// InsufficientEvidence is the INV-010 signal: the top similarity fell below
	// the sufficiency threshold (or nothing was retrieved). The generator must
	// then state that evidence is insufficient rather than fabricate (CARD-007).
	InsufficientEvidence bool
	// NeedsClarification is set when a follow-up referenced prior context but the
	// session had no prior turn to resolve it against (AC-070): no scope assumed.
	NeedsClarification bool
	// Answer is the generated, cited answer (CARD-007). It is nil when no Generator
	// is configured (CARD-006 read-path-only deployment); when present its
	// InsufficientEvidence mirrors the read-path signal and its Citations satisfy
	// INV-009 for a confident answer.
	Answer *Answer
}

// SubmitQuestion runs the retrieval read path: ground the question against the
// session's conversation context, retrieve, assemble, and record the turn.
func (s *Service) SubmitQuestion(ctx context.Context, in SubmitQuestionInput) (SubmitQuestionResult, error) {
	if in.ProjectID == "" {
		return SubmitQuestionResult{}, fmt.Errorf("query: project id is required")
	}
	if strings.TrimSpace(in.Question) == "" {
		return SubmitQuestionResult{}, fmt.Errorf("query: question is required")
	}

	sessionID := in.SessionID
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	questionID := uuid.NewString()
	s.obs.QuestionSubmitted(ctx, in.ProjectID, questionID)

	// answerStart anchors the end-to-end answer latency (NFR-002 p95): it spans the
	// whole answer path (retrieve+assemble+generate) and is handed to the generator
	// so the answer_latency histogram records the real figure, not 0.
	answerStart := time.Now()

	// NFR-002: bound the WHOLE answer path (retrieve+assemble+generate) with a single
	// deadline set HERE, at the answer-path entry, so total wall-clock cannot exceed
	// the budget even though embedding/LLM carry their own larger sub-timeouts. Only
	// when a generator is configured; the read-path-only deployment (no LLM) is not
	// answer-bounded. The generator inherits this deadline (no double-wrapping).
	if s.gen != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.opts.AnswerBudget)
		defer cancel()
	}

	// Serialize the load->mutate->save cycle for this session so concurrent
	// questions on the same (project, session) cannot race or drop a turn.
	release := s.sessions.acquire(convKey(sessionID, in.ProjectID))
	defer release()

	conv, _, err := s.convs.Load(ctx, sessionID, in.ProjectID)
	if err != nil {
		return SubmitQuestionResult{}, fmt.Errorf("query: load conversation: %w", err)
	}

	resolved := resolveFollowUp(in.Question, conv)

	// CARD-013: resolve the answer mode. An explicit input mode wins; otherwise
	// classify the question heuristically so an unannotated "what are the risks in
	// X?" / "onboarding plan" still routes to the specialized flow.
	mode := in.Mode
	if mode == modes.ModeStandard {
		mode = modes.Classify(in.Question)
	}

	// CARD-013: shape retrieval for the mode. ShapeQuery expands the search text
	// with mode-relevant keywords (tests/ADRs/error-handling for risk; README/
	// docker-compose/Makefile/docs for onboarding) and TopK widens the candidate
	// set so the generation prompt reasons over the whole module/repo shape. The
	// standard mode is unchanged.
	queryText := modes.ShapeQuery(mode, resolved.Text)
	topK := modes.TopK(mode, s.opts.TopK)

	// Retrieve (vector-first). Timed for the NFR-003 latency metric.
	start := time.Now()
	hits, err := s.retriever.Retrieve(ctx, search.Request{
		ProjectID:  in.ProjectID,
		SnapshotID: in.SnapshotID,
		QueryText:  queryText,
		TopK:       topK,
	})
	if err != nil {
		return SubmitQuestionResult{}, fmt.Errorf("query: retrieve: %w", err)
	}
	s.obs.RetrievalQuery(ctx, in.ProjectID, time.Since(start), len(hits))

	// Optional reranking (CARD-009, COMP-019, ADR-0004): reorder the hybrid hits by
	// question relevance via EXT-004 before assembly. The reranker ACL degrades
	// gracefully — when EXT-004 is absent, unreachable, or over the NFR-004 budget it
	// returns the raw FR-011 order — so this step never returns an error and never
	// fails the query (AC-035).
	if s.reranker != nil {
		hits = s.reranker.Apply(ctx, in.ProjectID, resolved.Text, hits)
	}

	// Assemble a token-budgeted context, reserving budget for the prior turns so
	// the combined prompt stays within budget (FR-013 + FR-023).
	reserved := s.reservedConversationTokens(conv)
	assembled := s.assembler.Assemble(hits, reserved)
	s.obs.ContextAssembly(ctx, in.ProjectID, assembled.TotalTokens)

	insufficient := isInsufficient(hits, s.opts.SufficiencyThreshold)

	// Generate the grounded answer through the Generator seam (CARD-007). The
	// generator owns the EXT-002 anti-corruption layer: LLM data-policy enforcement
	// (deny short-circuit / mask), citation enforcement (INV-009), and the
	// insufficient-evidence path (INV-010). A typed error (LLM unavailable, policy
	// denied) is propagated so the HTTP boundary can map it; the turn is NOT
	// recorded in that case so a transient failure leaves no half-answered turn.
	var answer *Answer
	if s.gen != nil {
		a, gerr := s.gen.Generate(ctx, GenerateInput{
			ProjectID:            in.ProjectID,
			QuestionID:           questionID,
			Question:             in.Question,
			SnapshotID:           in.SnapshotID,
			Context:              assembled,
			Conversation:         conv.Turns(),
			InsufficientEvidence: insufficient,
			Mode:                 mode,
			StartedAt:            answerStart,
		})
		if gerr != nil {
			return SubmitQuestionResult{}, fmt.Errorf("query: generate answer: %w", gerr)
		}
		// CARD-013: deterministically enforce the absence-evidence acceptance
		// criteria the LLM cannot be relied on for — a "missing tests" risk citing
		// the module directory (AC-026) and an explicit "no setup docs" onboarding
		// note (AC-029). No-op for standard mode or the insufficient-evidence path.
		applyModeShaping(mode, &a, hits)
		answer = &a
	}

	// Record the turn so subsequent follow-ups can resolve against it (FR-023). The
	// answer text (when generated) is stored so a follow-up has both sides of the
	// exchange in its short-term context.
	turn := Turn{
		Question:  in.Question,
		Topic:     resolved.Topic,
		CreatedAt: time.Now(),
	}
	if answer != nil {
		turn.Answer = answer.Text
	}
	conv.AddTurn(turn)
	if err := s.convs.Save(ctx, conv); err != nil {
		return SubmitQuestionResult{}, fmt.Errorf("query: save conversation: %w", err)
	}

	return SubmitQuestionResult{
		QuestionID:           questionID,
		SessionID:            sessionID,
		ResolvedQuery:        resolved.Text,
		Mode:                 mode,
		Chunks:               hits,
		Context:              assembled,
		InsufficientEvidence: insufficient,
		NeedsClarification:   resolved.NeedsClarification,
		Answer:               answer,
	}, nil
}

// reservedConversationTokens estimates the budget the prior turns consume so the
// assembler can keep the combined prompt within budget. Each retained turn's
// question (and answer, when present) is counted at the approximate 4-chars/token
// rate used by the assembler.
func (s *Service) reservedConversationTokens(conv *Conversation) int {
	var chars int
	for _, t := range conv.Turns() {
		chars += len(t.Question) + len(t.Answer)
	}
	return (chars + 3) / 4
}

// isInsufficient implements the INV-010 seam: evidence is insufficient when no
// chunk was retrieved or the best similarity is below the threshold.
func isInsufficient(hits []search.ChunkHit, threshold float64) bool {
	if len(hits) == 0 {
		return true
	}
	best := hits[0].Score
	for _, h := range hits[1:] {
		if h.Score > best {
			best = h.Score
		}
	}
	return best < threshold
}
