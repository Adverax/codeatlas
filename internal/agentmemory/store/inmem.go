package store

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/adverax/codeatlas/internal/agentmemory/api"
	"github.com/adverax/codeatlas/internal/agentmemory/memory"
)

// InMemory is a concurrency-safe, infrastructure-free implementation of all three
// agent-memory ports (service.Repository, service.CitationValidator,
// api.RetrievalPort). It lets the service and retrieval contracts be exercised in
// unit tests (and a CTX-003 wiring smoke test) without a database. The persistent
// adapter is Store.
type InMemory struct {
	mu sync.Mutex
	// byKey indexes entries by their idempotency key (project_id, content_hash,
	// source_key) so re-storing identical content+source updates in place (AC-067).
	byKey map[string]memory.Entry
	order []string // insertion/update order of keys for stable, recency-style output
	// chunks records which (project, chunk) pairs "exist" for citation validation.
	chunks map[string]bool
}

// Compile-time assertions mirroring the pgx Store.
var (
	_ memRepository     = (*InMemory)(nil)
	_ memValidator      = (*InMemory)(nil)
	_ api.RetrievalPort = (*InMemory)(nil)
)

// memRepository / memValidator mirror service.Repository / service.CitationValidator
// without importing the service package here (avoids a needless coupling; the real
// assertions live in store.go and the service tests).
type memRepository interface {
	Upsert(ctx context.Context, e memory.Entry) (memory.Entry, bool, error)
}
type memValidator interface {
	ExistingChunks(ctx context.Context, projectID string, chunkIDs []string) (map[string]bool, error)
}

// NewInMemory builds an empty in-memory store.
func NewInMemory() *InMemory {
	return &InMemory{byKey: map[string]memory.Entry{}, chunks: map[string]bool{}}
}

// AddChunk registers a (project, chunk) pair as existing for citation validation.
func (m *InMemory) AddChunk(projectID, chunkID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chunks[projectID+"\x00"+chunkID] = true
}

// ExistingChunks returns the subset of chunkIDs registered via AddChunk.
func (m *InMemory) ExistingChunks(_ context.Context, projectID string, chunkIDs []string) (map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]bool, len(chunkIDs))
	for _, id := range chunkIDs {
		if m.chunks[projectID+"\x00"+id] {
			out[id] = true
		}
	}
	return out, nil
}

// Upsert idempotently stores e (AC-067): identical (project, content_hash,
// source_key) refreshes the entry and reports created=false.
func (m *InMemory) Upsert(_ context.Context, e memory.Entry) (memory.Entry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := e.ProjectID() + "\x00" + e.ContentHash() + "\x00" + e.SourceKey()
	if existing, ok := m.byKey[key]; ok {
		// Refresh updated_at while preserving identity and creation time.
		refreshed := memory.Rehydrate(memory.RehydrateParams{
			ID:          existing.ID(),
			ProjectID:   e.ProjectID(),
			Type:        e.Type(),
			Content:     e.Content(),
			Confidence:  e.Confidence(),
			Citations:   e.Citations(),
			ContentHash: e.ContentHash(),
			SourceKey:   e.SourceKey(),
			CreatedAt:   existing.CreatedAt(),
			UpdatedAt:   e.UpdatedAt(),
		})
		m.byKey[key] = refreshed
		m.touch(key)
		return refreshed, false, nil
	}
	id := e.ID()
	if id == "" {
		id = uuid.NewString()
	}
	stored := memory.Rehydrate(memory.RehydrateParams{
		ID:          id,
		ProjectID:   e.ProjectID(),
		Type:        e.Type(),
		Content:     e.Content(),
		Confidence:  e.Confidence(),
		Citations:   e.Citations(),
		ContentHash: e.ContentHash(),
		SourceKey:   e.SourceKey(),
		CreatedAt:   e.CreatedAt(),
		UpdatedAt:   e.UpdatedAt(),
	})
	m.byKey[key] = stored
	m.order = append(m.order, key)
	return stored, true, nil
}

// touch moves key to the most-recent position so QueryMemories mimics the
// store's updated_at DESC ordering.
func (m *InMemory) touch(key string) {
	for i, k := range m.order {
		if k == key {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.order = append(m.order, key)
}

// QueryMemories filters by project/type/keyword and returns most-recent-first.
func (m *InMemory) QueryMemories(_ context.Context, q api.Query) ([]memory.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	typeSet := map[memory.MemoryType]bool{}
	for _, t := range q.Types {
		typeSet[t] = true
	}
	kw := strings.ToLower(q.Keyword)

	out := make([]memory.Entry, 0, len(m.order))
	// Walk newest-first.
	for i := len(m.order) - 1; i >= 0; i-- {
		e := m.byKey[m.order[i]]
		if e.ProjectID() != q.ProjectID {
			continue
		}
		if len(typeSet) > 0 && !typeSet[e.Type()] {
			continue
		}
		if kw != "" && !strings.Contains(strings.ToLower(e.Content()), kw) {
			continue
		}
		out = append(out, e)
		if len(out) >= q.EffectiveLimit() {
			break
		}
	}
	// Stable secondary sort by updated_at then id for deterministic ties.
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].UpdatedAt().Equal(out[j].UpdatedAt()) {
			return out[i].UpdatedAt().After(out[j].UpdatedAt())
		}
		return out[i].ID() > out[j].ID()
	})
	return out, nil
}
