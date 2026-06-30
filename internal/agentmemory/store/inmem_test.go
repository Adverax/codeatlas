package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/agentmemory/api"
	"github.com/adverax/codeatlas/internal/agentmemory/memory"
	"github.com/adverax/codeatlas/internal/agentmemory/store"
)

func mustEntry(t *testing.T, projectID string, mt memory.MemoryType, content, chunkID string, at time.Time) memory.Entry {
	t.Helper()
	e, err := memory.New(memory.Params{
		ProjectID:  projectID,
		Type:       mt,
		Content:    content,
		Confidence: memory.ConfidenceHigh,
		Citations:  []memory.SourceCitation{{ChunkID: chunkID}},
		Now:        at,
	})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	return e
}

func TestInMemory_RetrievalByType(t *testing.T) {
	const projectID = "proj-1"
	mem := store.NewInMemory()
	base := time.Now().UTC()

	seed := []memory.Entry{
		mustEntry(t, projectID, memory.TypeArchitectureDecision, "use postgres", "c1", base),
		mustEntry(t, projectID, memory.TypeBusinessRule, "payments idempotent", "c2", base.Add(time.Second)),
		mustEntry(t, projectID, memory.TypeArchitectureDecision, "modular monolith", "c3", base.Add(2*time.Second)),
		mustEntry(t, "other-project", memory.TypeArchitectureDecision, "leak check", "c4", base),
	}
	for _, e := range seed {
		if _, _, err := mem.Upsert(context.Background(), e); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}

	// Filter by a single type — only this project's decisions, newest first.
	got, err := mem.QueryMemories(context.Background(), api.Query{
		ProjectID: projectID,
		Types:     []memory.MemoryType{memory.TypeArchitectureDecision},
	})
	if err != nil {
		t.Fatalf("QueryMemories: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("type filter returned %d entries, want 2", len(got))
	}
	if got[0].Content() != "modular monolith" {
		t.Errorf("newest-first ordering broken: got %q first", got[0].Content())
	}
	for _, e := range got {
		if e.ProjectID() != projectID {
			t.Errorf("project leak: got entry for %q", e.ProjectID())
		}
		if e.Type() != memory.TypeArchitectureDecision {
			t.Errorf("type filter leak: got %q", e.Type())
		}
	}

	// No type filter — all of this project's entries (still project-scoped).
	all, err := mem.QueryMemories(context.Background(), api.Query{ProjectID: projectID})
	if err != nil {
		t.Fatalf("QueryMemories all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("unfiltered returned %d, want 3", len(all))
	}

	// Keyword filter.
	kw, err := mem.QueryMemories(context.Background(), api.Query{ProjectID: projectID, Keyword: "payments"})
	if err != nil {
		t.Fatalf("QueryMemories keyword: %v", err)
	}
	if len(kw) != 1 || kw[0].Type() != memory.TypeBusinessRule {
		t.Fatalf("keyword filter = %v, want single business_rule", kw)
	}
}

func TestInMemory_Idempotent(t *testing.T) {
	const projectID = "proj-1"
	mem := store.NewInMemory()
	e := mustEntry(t, projectID, memory.TypeBusinessRule, "payments idempotent", "c1", time.Now().UTC())

	first, created, err := mem.Upsert(context.Background(), e)
	if err != nil || !created {
		t.Fatalf("first upsert: created=%v err=%v", created, err)
	}
	_, created2, err := mem.Upsert(context.Background(), e)
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if created2 {
		t.Fatal("re-storing identical content+source must not create a duplicate")
	}
	all, _ := mem.QueryMemories(context.Background(), api.Query{ProjectID: projectID})
	if len(all) != 1 || all[0].ID() != first.ID() {
		t.Fatalf("expected single stable entry, got %d", len(all))
	}
}
