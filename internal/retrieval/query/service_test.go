package query

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// fakeRetriever records the requests it received and returns a fixed hit list. It
// lets tests assert what query text (and therefore scope) retrieval ran with.
type fakeRetriever struct {
	gotRequests []search.Request
	hits        []search.ChunkHit
	err         error
}

func (f *fakeRetriever) Retrieve(_ context.Context, req search.Request) ([]search.ChunkHit, error) {
	f.gotRequests = append(f.gotRequests, req)
	if f.err != nil {
		return nil, f.err
	}
	return f.hits, nil
}

// stubRetrieverFunc is a stateless, concurrency-safe Retriever for the concurrent
// test (it records nothing, so there is no shared mutable state to race on).
type stubRetrieverFunc func() []search.ChunkHit

func (f stubRetrieverFunc) Retrieve(context.Context, search.Request) ([]search.ChunkHit, error) {
	return f(), nil
}

func newTestService(t *testing.T, ret Retriever) *Service {
	t.Helper()
	svc, err := NewService(
		NewMemoryStore(10),
		ret,
		assembly.New(assembly.Options{MaxTokens: 4000, MaxChunks: 50}),
		nil, // no-op observer
		nil, // no generator (this card)
		Options{TopK: 10},
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// TestConversation_FollowUpUsesConversationContext covers AC-069: turn 1 about
// "the payments module", then turn 2 "What are the risks there?" must resolve
// "there" to the payments module and scope retrieval to it.
func TestConversation_FollowUpUsesConversationContext(t *testing.T) {
	ret := &fakeRetriever{hits: []search.ChunkHit{{ChunkID: "x", Content: "code", Score: 0.9}}}
	svc := newTestService(t, ret)
	ctx := context.Background()

	// Turn 1 establishes the topic.
	r1, err := svc.SubmitQuestion(ctx, SubmitQuestionInput{
		ProjectID: "proj-1",
		Question:  "Explain the payments module",
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Turn 2 is a follow-up in the same session.
	r2, err := svc.SubmitQuestion(ctx, SubmitQuestionInput{
		ProjectID: "proj-1",
		SessionID: r1.SessionID,
		Question:  "What are the risks there?",
	})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}

	if r2.NeedsClarification {
		t.Error("follow-up with prior context should not need clarification")
	}
	// The retrieval query for turn 2 must carry the payments-module scope.
	last := ret.gotRequests[len(ret.gotRequests)-1]
	if !strings.Contains(strings.ToLower(last.QueryText), "payments") {
		t.Errorf("follow-up retrieval query %q does not resolve 'there' to the payments module", last.QueryText)
	}
	if !strings.Contains(strings.ToLower(r2.ResolvedQuery), "payments") {
		t.Errorf("resolved query %q not scoped to payments", r2.ResolvedQuery)
	}
}

// TestConversation_NewSessionStartsFresh covers AC-070: a brand-new session asking
// "What are the risks there?" must not assume any prior module context; it flags
// that clarification is needed and does not inject a scope.
func TestConversation_NewSessionStartsFresh(t *testing.T) {
	ret := &fakeRetriever{hits: nil}
	svc := newTestService(t, ret)

	res, err := svc.SubmitQuestion(context.Background(), SubmitQuestionInput{
		ProjectID: "proj-1",
		Question:  "What are the risks there?",
	})
	if err != nil {
		t.Fatalf("SubmitQuestion: %v", err)
	}

	if !res.NeedsClarification {
		t.Error("new session with a deictic reference must flag NeedsClarification (AC-070)")
	}
	// No module scope may be invented: the resolved query is just the question.
	if strings.Contains(strings.ToLower(res.ResolvedQuery), "payments") ||
		strings.Contains(strings.ToLower(res.ResolvedQuery), "module") {
		t.Errorf("new session must not assume scope; resolved query=%q", res.ResolvedQuery)
	}
	last := ret.gotRequests[len(ret.gotRequests)-1]
	if strings.TrimSpace(last.QueryText) != "What are the risks there?" {
		t.Errorf("retrieval query should be the bare question, got %q", last.QueryText)
	}
}

// TestSubmitQuestion_InsufficientEvidence verifies the INV-010 seam: when the best
// retrieved score is below the sufficiency threshold (or nothing is retrieved), the
// result flags InsufficientEvidence.
func TestSubmitQuestion_InsufficientEvidence(t *testing.T) {
	tests := []struct {
		name string
		hits []search.ChunkHit
		want bool
	}{
		{"no hits", nil, true},
		{"low score", []search.ChunkHit{{Score: 0.05}}, true},
		{"sufficient", []search.ChunkHit{{Score: 0.85, Content: "x"}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ret := &fakeRetriever{hits: tc.hits}
			svc := newTestService(t, ret)
			res, err := svc.SubmitQuestion(context.Background(), SubmitQuestionInput{
				ProjectID: "p", Question: "explain the cache layer",
			})
			if err != nil {
				t.Fatalf("SubmitQuestion: %v", err)
			}
			if res.InsufficientEvidence != tc.want {
				t.Errorf("InsufficientEvidence=%v want %v", res.InsufficientEvidence, tc.want)
			}
		})
	}
}

// TestSubmitQuestion_ScopedPerProject verifies a session is keyed by project so
// conversation context never leaks across projects (FR-019).
func TestSubmitQuestion_ScopedPerProject(t *testing.T) {
	ret := &fakeRetriever{hits: []search.ChunkHit{{Content: "x", Score: 0.9}}}
	svc := newTestService(t, ret)
	ctx := context.Background()

	r1, _ := svc.SubmitQuestion(ctx, SubmitQuestionInput{ProjectID: "p1", Question: "the billing service"})
	// Same session id but different project: must start fresh, no prior topic.
	r2, err := svc.SubmitQuestion(ctx, SubmitQuestionInput{ProjectID: "p2", SessionID: r1.SessionID, Question: "what about it?"})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if !r2.NeedsClarification {
		t.Error("cross-project session reuse must not carry prior context")
	}
}

// TestSubmitQuestion_ConcurrentSameSession fires N concurrent questions on the SAME
// (project, session) and asserts every turn is recorded — no lost update and no data
// race. Run under -race to catch the read-modify-write race the per-session lock and
// copy-on-load/atomic-save guard against.
func TestSubmitQuestion_ConcurrentSameSession(t *testing.T) {
	const n = 50
	// A stateless retriever: the shared fakeRetriever records requests in an unguarded
	// slice, which would itself race; here we only test the conversation RMW.
	ret := stubRetrieverFunc(func() []search.ChunkHit {
		return []search.ChunkHit{{Content: "x", Score: 0.9}}
	})
	store := NewMemoryStore(n + 5) // window large enough to retain every turn
	svc, err := NewService(store, ret, assembly.New(assembly.Options{MaxTokens: 4000, MaxChunks: 50}), nil, nil, Options{TopK: 10})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	const projectID, sessionID = "proj-1", "sess-1"
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			if _, err := svc.SubmitQuestion(context.Background(), SubmitQuestionInput{
				ProjectID: projectID, SessionID: sessionID, Question: "explain the cache layer",
			}); err != nil {
				t.Errorf("SubmitQuestion: %v", err)
			}
		}()
	}
	wg.Wait()

	conv, found, err := store.Load(context.Background(), sessionID, projectID)
	if err != nil || !found {
		t.Fatalf("Load: found=%v err=%v", found, err)
	}
	if got := len(conv.Turns()); got != n {
		t.Fatalf("recorded %d turns; want %d (lost update under concurrency)", got, n)
	}
}

// TestSubmitQuestion_Validation checks input guards.
func TestSubmitQuestion_Validation(t *testing.T) {
	svc := newTestService(t, &fakeRetriever{})
	if _, err := svc.SubmitQuestion(context.Background(), SubmitQuestionInput{Question: "x"}); err == nil {
		t.Error("expected error for missing project id")
	}
	if _, err := svc.SubmitQuestion(context.Background(), SubmitQuestionInput{ProjectID: "p", Question: "  "}); err == nil {
		t.Error("expected error for blank question")
	}
}
