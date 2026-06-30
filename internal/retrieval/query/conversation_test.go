package query

import (
	"context"
	"testing"
)

// TestConversation_SlidingWindowEvictsOldest verifies AGG-004's window invariant:
// at most maxTurns are retained.
func TestConversation_SlidingWindowEvictsOldest(t *testing.T) {
	c := NewConversation("s", "p", 3)
	for i := 0; i < 5; i++ {
		c.AddTurn(Turn{Question: string(rune('A' + i))})
	}
	turns := c.Turns()
	if len(turns) != 3 {
		t.Fatalf("retained %d turns; want 3", len(turns))
	}
	if turns[0].Question != "C" || turns[2].Question != "E" {
		t.Errorf("window did not keep the most recent 3 turns: %+v", turns)
	}
}

// TestMemoryStore_LoadMissReturnsFreshConversation verifies a missing session
// loads a fresh (empty) conversation rather than an error (AC-070 path).
func TestMemoryStore_LoadMissReturnsFreshConversation(t *testing.T) {
	m := NewMemoryStore(5)
	conv, found, err := m.Load(context.Background(), "new", "proj")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if found {
		t.Error("expected found=false for a new session")
	}
	if conv.HasPriorTurns() {
		t.Error("a fresh conversation must have no prior turns")
	}
}

// TestMemoryStore_RoundTrip verifies save/load persists turns within a session.
func TestMemoryStore_RoundTrip(t *testing.T) {
	m := NewMemoryStore(5)
	ctx := context.Background()
	conv, _, _ := m.Load(ctx, "s", "p")
	conv.AddTurn(Turn{Question: "q1", Topic: "billing"})
	if err := m.Save(ctx, conv); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, found, _ := m.Load(ctx, "s", "p")
	if !found {
		t.Fatal("expected the saved conversation to be found")
	}
	last, ok := got.LastTurn()
	if !ok || last.Topic != "billing" {
		t.Errorf("round-trip lost the turn: %+v", got.Turns())
	}
}

// TestResolveFollowUp covers the grounding heuristic directly.
func TestResolveFollowUp(t *testing.T) {
	t.Run("self-contained question is its own topic", func(t *testing.T) {
		conv := NewConversation("s", "p", 5)
		r := resolveFollowUp("Explain the auth module", conv)
		if r.NeedsClarification {
			t.Error("self-contained question should not need clarification")
		}
		if r.Topic != "Explain the auth module" {
			t.Errorf("topic=%q", r.Topic)
		}
	})
	t.Run("deictic with prior turn resolves scope", func(t *testing.T) {
		conv := NewConversation("s", "p", 5)
		conv.AddTurn(Turn{Question: "Explain the payments module", Topic: "Explain the payments module"})
		r := resolveFollowUp("What are the risks there?", conv)
		if r.NeedsClarification {
			t.Error("should resolve against prior turn")
		}
		if !contains(r.Text, "payments") {
			t.Errorf("resolved text %q not scoped to payments", r.Text)
		}
	})
	t.Run("deictic determiner before a noun is self-contained", func(t *testing.T) {
		// Regression: "this project" is a determiner+noun, not an anaphoric
		// reference, so even WITH a prior turn it must NOT be treated as a follow-up
		// and the prior topic must NOT be prepended.
		conv := NewConversation("s", "p", 5)
		conv.AddTurn(Turn{Question: "Explain the payments module", Topic: "Explain the payments module"})
		r := resolveFollowUp("How does this project handle auth?", conv)
		if r.NeedsClarification {
			t.Error("self-contained question should not need clarification")
		}
		if r.Topic != "How does this project handle auth?" {
			t.Errorf("self-contained question should be its own topic, got %q", r.Topic)
		}
		if r.Text != "How does this project handle auth?" {
			t.Errorf("prior topic must not be prepended, got %q", r.Text)
		}
		if contains(r.Text, "payments") {
			t.Errorf("must not over-prepend prior topic: %q", r.Text)
		}
	})
	t.Run("deictic without prior turn needs clarification", func(t *testing.T) {
		conv := NewConversation("s", "p", 5)
		r := resolveFollowUp("What are the risks there?", conv)
		if !r.NeedsClarification {
			t.Error("deictic with no prior turn must need clarification")
		}
		if r.Topic != "" {
			t.Errorf("no topic should be assumed, got %q", r.Topic)
		}
	})
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
