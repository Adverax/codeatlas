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

// Generator is the answer-generation seam (CARD-007). It consumes the assembled
// context and produces a cited answer (enforcing INV-009/INV-010). This card never
// calls it; it exists so SubmitQuestion can be extended without changing callers.
type Generator interface {
	Generate(ctx context.Context, in GenerateInput) (Answer, error)
}

// GenerateInput is the (future) generator input.
type GenerateInput struct {
	ProjectID            string
	Question             string
	Context              assembly.AssembledContext
	InsufficientEvidence bool
}

// Answer is the (future) generated answer. Defined here as the seam's return type.
type Answer struct {
	Text      string
	Citations []assembly.ContextChunk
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
	return o
}

// Service orchestrates the retrieval read path. It is safe for concurrent use.
type Service struct {
	convs     Store
	retriever Retriever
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
}

// SubmitQuestionResult is the retrieval read-path result.
type SubmitQuestionResult struct {
	// QuestionID identifies this turn.
	QuestionID string
	// SessionID echoes the (possibly newly created) session.
	SessionID string
	// ResolvedQuery is the follow-up-grounded text actually searched with.
	ResolvedQuery string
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

	// Serialize the load->mutate->save cycle for this session so concurrent
	// questions on the same (project, session) cannot race or drop a turn.
	release := s.sessions.acquire(convKey(sessionID, in.ProjectID))
	defer release()

	conv, _, err := s.convs.Load(ctx, sessionID, in.ProjectID)
	if err != nil {
		return SubmitQuestionResult{}, fmt.Errorf("query: load conversation: %w", err)
	}

	resolved := resolveFollowUp(in.Question, conv)

	// Retrieve (vector-first). Timed for the NFR-003 latency metric.
	start := time.Now()
	hits, err := s.retriever.Retrieve(ctx, search.Request{
		ProjectID:  in.ProjectID,
		SnapshotID: in.SnapshotID,
		QueryText:  resolved.Text,
		TopK:       s.opts.TopK,
	})
	if err != nil {
		return SubmitQuestionResult{}, fmt.Errorf("query: retrieve: %w", err)
	}
	s.obs.RetrievalQuery(ctx, in.ProjectID, time.Since(start), len(hits))

	// Assemble a token-budgeted context, reserving budget for the prior turns so
	// the combined prompt stays within budget (FR-013 + FR-023).
	reserved := s.reservedConversationTokens(conv)
	assembled := s.assembler.Assemble(hits, reserved)
	s.obs.ContextAssembly(ctx, in.ProjectID, assembled.TotalTokens)

	insufficient := isInsufficient(hits, s.opts.SufficiencyThreshold)

	// Record the turn so subsequent follow-ups can resolve against it (FR-023).
	// The Answer is filled by CARD-007's generator; here it stays empty.
	conv.AddTurn(Turn{
		Question:  in.Question,
		Topic:     resolved.Topic,
		CreatedAt: time.Now(),
	})
	if err := s.convs.Save(ctx, conv); err != nil {
		return SubmitQuestionResult{}, fmt.Errorf("query: save conversation: %w", err)
	}

	return SubmitQuestionResult{
		QuestionID:           questionID,
		SessionID:            sessionID,
		ResolvedQuery:        resolved.Text,
		Chunks:               hits,
		Context:              assembled,
		InsufficientEvidence: insufficient,
		NeedsClarification:   resolved.NeedsClarification,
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
