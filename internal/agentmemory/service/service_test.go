package service_test

import (
	"context"
	"errors"
	"testing"
	"testing/quick"

	"github.com/adverax/codeatlas/internal/agentmemory/api"
	"github.com/adverax/codeatlas/internal/agentmemory/memory"
	"github.com/adverax/codeatlas/internal/agentmemory/service"
	"github.com/adverax/codeatlas/internal/agentmemory/store"
)

// newService wires the service over the in-memory store (repository + validator),
// pre-registering the given existing chunks for citation validation.
func newService(t *testing.T, projectID string, existingChunks ...string) (*service.Service, *store.InMemory) {
	t.Helper()
	mem := store.NewInMemory()
	for _, c := range existingChunks {
		mem.AddChunk(projectID, c)
	}
	return service.New(mem, mem), mem
}

// AC-065: a confirmed architecture decision backed by an existing chunk with
// confidence=high is stored and emits AgentMemoryStored.
func TestAgentMemory_StoresConfirmedDecision(t *testing.T) {
	const projectID = "proj-1"
	svc, _ := newService(t, projectID, "chunk-adr")

	res, err := svc.StoreAgentMemory(context.Background(), service.Command{
		ProjectID:  projectID,
		Type:       string(memory.TypeArchitectureDecision),
		Content:    "PostgreSQL chosen over MongoDB",
		Confidence: string(memory.ConfidenceHigh),
		ChunkIDs:   []string{"chunk-adr"},
	})
	if err != nil {
		t.Fatalf("StoreAgentMemory: %v", err)
	}
	if !res.Created {
		t.Fatal("expected a newly created entry")
	}
	if res.Entry.Type() != memory.TypeArchitectureDecision {
		t.Errorf("memory_type = %q, want architecture_decision", res.Entry.Type())
	}
	if res.Entry.Confidence() != memory.ConfidenceHigh {
		t.Errorf("confidence = %q, want high", res.Entry.Confidence())
	}
	if got := res.Entry.ChunkIDs(); len(got) != 1 || got[0] != "chunk-adr" {
		t.Errorf("citations = %v, want [chunk-adr]", got)
	}
	if res.Event.MemoryID == "" || res.Event.ProjectID != projectID || !res.Event.Created {
		t.Errorf("unexpected event: %+v", res.Event)
	}
}

// AC-066: an inference with no supporting chunk is not persisted. Two shapes are
// covered: no citation at all, and a citation that references a non-existent chunk.
func TestAgentMemory_DoesNotStoreUnconfirmedInference(t *testing.T) {
	const projectID = "proj-1"

	t.Run("no citation", func(t *testing.T) {
		svc, mem := newService(t, projectID)
		_, err := svc.StoreAgentMemory(context.Background(), service.Command{
			ProjectID:  projectID,
			Type:       string(memory.TypeConvention),
			Content:    "the team probably uses microservices based on naming conventions",
			Confidence: string(memory.ConfidenceHigh),
		})
		if !errors.Is(err, memory.ErrNoCitation) {
			t.Fatalf("err = %v, want ErrNoCitation", err)
		}
		assertEmpty(t, mem, projectID)
	})

	t.Run("citation references unknown chunk", func(t *testing.T) {
		svc, mem := newService(t, projectID, "chunk-real")
		_, err := svc.StoreAgentMemory(context.Background(), service.Command{
			ProjectID:  projectID,
			Type:       string(memory.TypeConvention),
			Content:    "inferred convention",
			Confidence: string(memory.ConfidenceHigh),
			ChunkIDs:   []string{"chunk-does-not-exist"},
		})
		if !errors.Is(err, memory.ErrNoCitation) {
			t.Fatalf("err = %v, want ErrNoCitation", err)
		}
		assertEmpty(t, mem, projectID)
	})
}

// AC-067: storing identical content+source twice does not create a duplicate; the
// existing entry's updated_at is refreshed and the same identity is returned.
func TestAgentMemory_IdempotentForSameContentAndSource(t *testing.T) {
	const projectID = "proj-1"
	svc, mem := newService(t, projectID, "chunk-rule")
	cmd := service.Command{
		ProjectID:  projectID,
		Type:       string(memory.TypeBusinessRule),
		Content:    "payments use idempotency keys",
		Confidence: string(memory.ConfidenceHigh),
		ChunkIDs:   []string{"chunk-rule"},
	}

	first, err := svc.StoreAgentMemory(context.Background(), cmd)
	if err != nil {
		t.Fatalf("first store: %v", err)
	}
	if !first.Created {
		t.Fatal("first store should create")
	}

	second, err := svc.StoreAgentMemory(context.Background(), cmd)
	if err != nil {
		t.Fatalf("second store: %v", err)
	}
	if second.Created {
		t.Fatal("second store must NOT create a duplicate (AC-067)")
	}
	if second.Entry.ID() != first.Entry.ID() {
		t.Errorf("idempotent store changed identity: %s -> %s", first.Entry.ID(), second.Entry.ID())
	}
	if !second.Entry.UpdatedAt().After(first.Entry.UpdatedAt()) &&
		!second.Entry.UpdatedAt().Equal(first.Entry.UpdatedAt()) {
		t.Errorf("updated_at went backwards: %v -> %v", first.Entry.UpdatedAt(), second.Entry.UpdatedAt())
	}

	got, err := mem.QueryMemories(context.Background(), queryAll(projectID))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected exactly 1 entry after idempotent re-store, got %d", len(got))
	}
}

// AC-068: an invalid memory_type is rejected as a validation error (422) and not
// persisted.
func TestAgentMemory_RejectsInvalidMemoryType(t *testing.T) {
	const projectID = "proj-1"
	svc, mem := newService(t, projectID, "chunk-x")
	_, err := svc.StoreAgentMemory(context.Background(), service.Command{
		ProjectID:  projectID,
		Type:       "invalid_type",
		Content:    "whatever",
		Confidence: string(memory.ConfidenceHigh),
		ChunkIDs:   []string{"chunk-x"},
	})
	if !errors.Is(err, memory.ErrInvalidMemoryType) {
		t.Fatalf("err = %v, want ErrInvalidMemoryType", err)
	}
	if !service.IsValidationError(err) {
		t.Errorf("IsValidationError(err) = false, want true (maps to 422)")
	}
	assertEmpty(t, mem, projectID)
}

// INV-011 (AC-066): a command carrying ONLY external refs and no chunk citation
// is rejected — external-only provenance never satisfies the confirmed-chunk
// minimum and nothing is persisted.
func TestAgentMemory_RejectsExternalOnlyCitation(t *testing.T) {
	const projectID = "proj-1"
	svc, mem := newService(t, projectID, "chunk-real")
	_, err := svc.StoreAgentMemory(context.Background(), service.Command{
		ProjectID:    projectID,
		Type:         string(memory.TypeArchitectureDecision),
		Content:      "fabricated decision with only an external link",
		Confidence:   string(memory.ConfidenceHigh),
		ExternalRefs: []string{"https://example.invalid/fabricated"},
	})
	if !errors.Is(err, memory.ErrNoCitation) {
		t.Fatalf("err = %v, want ErrNoCitation", err)
	}
	if !service.IsValidationError(err) {
		t.Errorf("IsValidationError(err) = false, want true (maps to 422)")
	}
	assertEmpty(t, mem, projectID)
}

// INV-011 (AC-066): a command whose chunk ids do not exist is rejected even when
// an external ref is attached — the external ref cannot rescue an unconfirmed
// inference.
func TestAgentMemory_RejectsUnconfirmedChunkWithExternalRef(t *testing.T) {
	const projectID = "proj-1"
	svc, mem := newService(t, projectID, "chunk-real")
	_, err := svc.StoreAgentMemory(context.Background(), service.Command{
		ProjectID:    projectID,
		Type:         string(memory.TypeArchitectureDecision),
		Content:      "decision citing a non-existent chunk plus a link",
		Confidence:   string(memory.ConfidenceHigh),
		ChunkIDs:     []string{"chunk-does-not-exist"},
		ExternalRefs: []string{"https://example.invalid/link"},
	})
	if !errors.Is(err, memory.ErrNoCitation) {
		t.Fatalf("err = %v, want ErrNoCitation", err)
	}
	assertEmpty(t, mem, projectID)
}

// A command with at least one real chunk plus an extra external ref is accepted;
// the external ref is retained as additional provenance on the stored entry.
func TestAgentMemory_RetainsExternalRefWithConfirmedChunk(t *testing.T) {
	const projectID = "proj-1"
	const extRef = "https://adr/0008"
	svc, _ := newService(t, projectID, "chunk-real")
	res, err := svc.StoreAgentMemory(context.Background(), service.Command{
		ProjectID:    projectID,
		Type:         string(memory.TypeArchitectureDecision),
		Content:      "confirmed decision with a supporting external link",
		Confidence:   string(memory.ConfidenceHigh),
		ChunkIDs:     []string{"chunk-real"},
		ExternalRefs: []string{extRef},
	})
	if err != nil {
		t.Fatalf("StoreAgentMemory: %v", err)
	}
	if got := res.Entry.ChunkIDs(); len(got) != 1 || got[0] != "chunk-real" {
		t.Errorf("chunk citations = %v, want [chunk-real]", got)
	}
	hasExt := false
	for _, c := range res.Entry.Citations() {
		if c.ExternalRef == extRef {
			hasExt = true
		}
	}
	if !hasExt {
		t.Errorf("external ref %q not retained as additional provenance: %+v", extRef, res.Entry.Citations())
	}
}

// INV-012: a caller-supplied MinConfidence below the default floor does NOT lower
// the gate — a below-default-confidence entry is still rejected.
func TestAgentMemory_MinConfidenceCannotLowerGate(t *testing.T) {
	const projectID = "proj-1"
	svc, mem := newService(t, projectID, "chunk-real")
	_, err := svc.StoreAgentMemory(context.Background(), service.Command{
		ProjectID:     projectID,
		Type:          string(memory.TypeConvention),
		Content:       "low-confidence reasoning the agent tried to persist",
		Confidence:    string(memory.ConfidenceLow),
		ChunkIDs:      []string{"chunk-real"},
		MinConfidence: string(memory.ConfidenceLow), // attempt to lower the gate
	})
	if !errors.Is(err, memory.ErrBelowConfidenceThreshold) {
		t.Fatalf("err = %v, want ErrBelowConfidenceThreshold", err)
	}
	assertEmpty(t, mem, projectID)
}

// Property test for INV-011 at the service boundary: a memory is persisted IFF at
// least one citation references an EXISTING chunk. An always-present external ref
// never rescues an external-only or unconfirmed-chunk command (AC-066).
func TestProperty_INV011_ServiceRequiresConfirmedChunk(t *testing.T) {
	const projectID = "proj-prop"
	const existing = "chunk-exists"
	f := func(realChunk bool, tag string) bool {
		svc, mem := newService(t, projectID, existing)
		cmd := service.Command{
			ProjectID:    projectID,
			Type:         string(memory.TypeConvention),
			Content:      "content-" + tag,
			Confidence:   string(memory.ConfidenceHigh),
			ExternalRefs: []string{"https://ext/doc"}, // always attached
		}
		if realChunk {
			cmd.ChunkIDs = []string{existing}
		} else {
			cmd.ChunkIDs = []string{"missing-" + tag} // never registered
		}
		res, err := svc.StoreAgentMemory(context.Background(), cmd)
		if realChunk {
			return err == nil && entryCount(t, mem, projectID) == 1
		}
		return errors.Is(err, memory.ErrNoCitation) && entryCount(t, mem, projectID) == 0 && res.Created == false
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 300}); err != nil {
		t.Fatal(err)
	}
}

// entryCount returns the number of persisted entries for a project.
func entryCount(t *testing.T, mem *store.InMemory, projectID string) int {
	t.Helper()
	got, err := mem.QueryMemories(context.Background(), queryAll(projectID))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	return len(got)
}

func assertEmpty(t *testing.T, mem *store.InMemory, projectID string) {
	t.Helper()
	got, err := mem.QueryMemories(context.Background(), queryAll(projectID))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected no persisted entries, got %d", len(got))
	}
}

func queryAll(projectID string) api.Query { return api.Query{ProjectID: projectID} }
