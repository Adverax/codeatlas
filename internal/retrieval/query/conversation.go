package query

import (
	"context"
	"sync"
	"time"
)

// Conversation is the AGG-004 aggregate: a user Q&A session made of one or more
// turns. It maintains short-term conversational context (a bounded sliding window
// of recent turns) so follow-up questions stay coherent (FR-023). The window is
// the aggregate's invariant boundary: AddTurn enforces it so the in-memory context
// can never grow without bound.
//
// Answer-side invariants INV-009 (answer => >=1 citation) and INV-010
// (insufficient-evidence) are enforced where answers are PRODUCED — answer
// generation is CARD-007. This card stops at retrieval, so a Turn's Answer is left
// empty here; the generator fills and validates it through the Generator seam.
type Conversation struct {
	sessionID string
	projectID string
	turns     []Turn
	maxTurns  int
}

// Turn is one question/answer exchange in a conversation. Answer is empty until
// CARD-007 generates it; Topic is the short subject the retrieval layer resolved
// the question to (used to ground follow-ups, FR-023).
type Turn struct {
	Question  string
	Answer    string
	Topic     string
	CreatedAt time.Time
}

// DefaultMaxTurns is the sliding-window size: how many recent turns are retained
// to ground follow-ups. Older turns are evicted.
const DefaultMaxTurns = 10

// NewConversation builds an empty conversation for a session/project with the
// given window size (<=0 uses DefaultMaxTurns).
func NewConversation(sessionID, projectID string, maxTurns int) *Conversation {
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	return &Conversation{sessionID: sessionID, projectID: projectID, maxTurns: maxTurns}
}

// SessionID returns the conversation's session id.
func (c *Conversation) SessionID() string { return c.sessionID }

// ProjectID returns the project the conversation is scoped to.
func (c *Conversation) ProjectID() string { return c.projectID }

// Turns returns a copy of the retained turns, oldest first.
func (c *Conversation) Turns() []Turn {
	out := make([]Turn, len(c.turns))
	copy(out, c.turns)
	return out
}

// HasPriorTurns reports whether any prior turn exists. A brand-new session has
// none, which is how AC-070 distinguishes "no prior module context" from a
// resolvable follow-up.
func (c *Conversation) HasPriorTurns() bool { return len(c.turns) > 0 }

// LastTurn returns the most recent turn and true, or a zero Turn and false when
// the conversation is empty.
func (c *Conversation) LastTurn() (Turn, bool) {
	if len(c.turns) == 0 {
		return Turn{}, false
	}
	return c.turns[len(c.turns)-1], true
}

// clone returns a deep copy of the conversation. Turn is a value type (only
// strings + time), so copying the turns slice fully detaches the copy from the
// original — callers can mutate the copy without racing the stored value.
func (c *Conversation) clone() *Conversation {
	cp := *c
	cp.turns = make([]Turn, len(c.turns))
	copy(cp.turns, c.turns)
	return &cp
}

// AddTurn appends a turn and enforces the sliding-window invariant: at most
// maxTurns are retained, evicting the oldest.
func (c *Conversation) AddTurn(t Turn) {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now()
	}
	c.turns = append(c.turns, t)
	if len(c.turns) > c.maxTurns {
		c.turns = c.turns[len(c.turns)-c.maxTurns:]
	}
}

// Store is the conversation persistence port (COMP-017). The default
// implementation is in-memory; a Redis-backed adapter can replace it without
// touching the service (the FR-023 short-term context can live in Redis).
type Store interface {
	// Load returns the conversation for sessionID scoped to projectID. A miss
	// returns a fresh empty conversation (found=false) rather than an error, so a
	// new session starts cleanly (AC-070).
	Load(ctx context.Context, sessionID, projectID string) (*Conversation, bool, error)
	// Save persists the conversation.
	Save(ctx context.Context, conv *Conversation) error
}

// MemoryStore is an in-process, concurrency-safe Store. Conversations are keyed by
// (project_id, session_id) so sessions never leak across projects (FR-019).
type MemoryStore struct {
	mu       sync.Mutex
	byKey    map[string]*Conversation
	maxTurns int
}

// NewMemoryStore builds an in-memory conversation store with the given window
// size (<=0 uses DefaultMaxTurns).
func NewMemoryStore(maxTurns int) *MemoryStore {
	if maxTurns <= 0 {
		maxTurns = DefaultMaxTurns
	}
	return &MemoryStore{byKey: make(map[string]*Conversation), maxTurns: maxTurns}
}

func convKey(sessionID, projectID string) string { return projectID + "\x00" + sessionID }

// Load returns a deep COPY of the stored conversation (or a fresh one when none
// exists). Returning a copy — never the stored pointer — means a caller that
// mutates the result (AddTurn) cannot race a concurrent Load/Save of the same
// session: the read-modify-write operates on its own snapshot, and Save atomically
// replaces the stored value under the store lock.
func (m *MemoryStore) Load(_ context.Context, sessionID, projectID string) (*Conversation, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.byKey[convKey(sessionID, projectID)]; ok {
		return c.clone(), true, nil
	}
	return NewConversation(sessionID, projectID, m.maxTurns), false, nil
}

// Save atomically replaces the stored conversation under its (project, session)
// key with a private copy, so a later caller mutation of conv cannot reach into
// the store. Serialization of the load->mutate->save cycle per session is the
// caller's responsibility (the Query service holds a per-session lock).
func (m *MemoryStore) Save(_ context.Context, conv *Conversation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byKey[convKey(conv.sessionID, conv.projectID)] = conv.clone()
	return nil
}
