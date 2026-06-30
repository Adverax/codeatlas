package query

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// fakeGen is a scriptable Generator for service-level wiring tests.
type fakeGen struct {
	answer         Answer
	err            error
	calls          int
	gotIn          GenerateInput
	gotHasDeadline bool
}

func (f *fakeGen) Generate(ctx context.Context, in GenerateInput) (Answer, error) {
	f.calls++
	f.gotIn = in
	_, f.gotHasDeadline = ctx.Deadline()
	if f.err != nil {
		return Answer{}, f.err
	}
	return f.answer, nil
}

// blockingRetriever blocks until the ctx is cancelled, then returns ctx.Err — it
// lets a test prove the answer-path budget bounds retrieval, not just generation.
type blockingRetriever struct{}

func (blockingRetriever) Retrieve(ctx context.Context, _ search.Request) ([]search.ChunkHit, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func newGenService(t *testing.T, ret Retriever, gen Generator) *Service {
	t.Helper()
	svc, err := NewService(
		NewMemoryStore(10),
		ret,
		assembly.New(assembly.Options{MaxTokens: 4000, MaxChunks: 50}),
		nil, gen, Options{TopK: 10},
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// TestSubmitQuestion_WiresGeneratorAnswer: the generated answer is returned and the
// answer text is recorded on the conversation turn (FR-023 follow-up coherence).
func TestSubmitQuestion_WiresGeneratorAnswer(t *testing.T) {
	ret := &fakeRetriever{hits: []search.ChunkHit{{ChunkID: "c1", Content: "code", Score: 0.9}}}
	gen := &fakeGen{answer: Answer{
		Text:      "Facts:\n- thing [1]\n",
		Citations: []Citation{{ChunkID: "c1", FilePath: "f.go"}},
	}}
	svc := newGenService(t, ret, gen)

	res, err := svc.SubmitQuestion(context.Background(), SubmitQuestionInput{ProjectID: "p1", Question: "q"})
	if err != nil {
		t.Fatalf("SubmitQuestion: %v", err)
	}
	if res.Answer == nil || len(res.Answer.Citations) != 1 {
		t.Fatalf("answer not wired through: %+v", res.Answer)
	}
	if gen.calls != 1 {
		t.Fatalf("generator calls = %d, want 1", gen.calls)
	}

	// The turn answer is persisted so a follow-up sees both sides of the exchange.
	conv, _, err := svc.convs.Load(context.Background(), res.SessionID, "p1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	turns := conv.Turns()
	if len(turns) != 1 || turns[0].Answer != "Facts:\n- thing [1]\n" {
		t.Fatalf("turn answer not recorded: %+v", turns)
	}
}

// TestSubmitQuestion_GeneratorErrorDoesNotRecordTurn: a transient generator failure
// propagates and leaves no half-answered turn in the conversation.
func TestSubmitQuestion_GeneratorErrorDoesNotRecordTurn(t *testing.T) {
	ret := &fakeRetriever{hits: []search.ChunkHit{{ChunkID: "c1", Content: "code", Score: 0.9}}}
	sentinel := errors.New("llm boom")
	gen := &fakeGen{err: sentinel}
	svc := newGenService(t, ret, gen)

	_, err := svc.SubmitQuestion(context.Background(), SubmitQuestionInput{ProjectID: "p1", SessionID: "s1", Question: "q"})
	if !errors.Is(err, sentinel) {
		t.Fatalf("want sentinel error, got %v", err)
	}
	conv, _, _ := svc.convs.Load(context.Background(), "s1", "p1")
	if len(conv.Turns()) != 0 {
		t.Fatalf("no turn should be recorded on generator failure, got %d", len(conv.Turns()))
	}
}

// TestSubmitQuestion_PassesInsufficientFlagToGenerator: the INV-010 read-path
// signal reaches the generator.
func TestSubmitQuestion_PassesInsufficientFlagToGenerator(t *testing.T) {
	ret := &fakeRetriever{hits: nil} // no hits -> insufficient
	gen := &fakeGen{answer: Answer{Text: "insufficient", InsufficientEvidence: true}}
	svc := newGenService(t, ret, gen)
	if _, err := svc.SubmitQuestion(context.Background(), SubmitQuestionInput{ProjectID: "p1", Question: "q"}); err != nil {
		t.Fatalf("SubmitQuestion: %v", err)
	}
	if !gen.gotIn.InsufficientEvidence {
		t.Fatalf("generator should receive InsufficientEvidence=true")
	}
}

// TestSubmitQuestion_GeneratorInheritsBudgetDeadline covers NFR-002 whole-path
// scope: the single answer-budget deadline is set at the SubmitQuestion entry, so
// the generator runs under a ctx that already carries a deadline (it inherits it
// rather than wrapping its own).
func TestSubmitQuestion_GeneratorInheritsBudgetDeadline(t *testing.T) {
	ret := &fakeRetriever{hits: []search.ChunkHit{{ChunkID: "c1", Content: "code", Score: 0.9}}}
	gen := &fakeGen{answer: Answer{Text: "x", Citations: []Citation{{ChunkID: "c1"}}}}
	svc := newGenService(t, ret, gen)
	if _, err := svc.SubmitQuestion(context.Background(), SubmitQuestionInput{ProjectID: "p1", Question: "q"}); err != nil {
		t.Fatalf("SubmitQuestion: %v", err)
	}
	if !gen.gotHasDeadline {
		t.Fatalf("generator must inherit the answer-path budget deadline")
	}
}

// TestSubmitQuestion_AnswerBudgetBoundsWholePath covers the NFR-002 fix: the budget
// deadline set at entry bounds retrieve+assemble+generate, not just Generate. A
// retriever that blocks is cut off by the budget and the generator never runs.
func TestSubmitQuestion_AnswerBudgetBoundsWholePath(t *testing.T) {
	gen := &fakeGen{answer: Answer{Text: "x", Citations: []Citation{{ChunkID: "c1"}}}}
	svc, err := NewService(
		NewMemoryStore(10),
		blockingRetriever{},
		assembly.New(assembly.Options{MaxTokens: 4000, MaxChunks: 50}),
		nil, gen, Options{TopK: 10, AnswerBudget: 50 * time.Millisecond},
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	start := time.Now()
	_, err = svc.SubmitQuestion(context.Background(), SubmitQuestionInput{ProjectID: "p1", Question: "q"})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected the answer-path budget to abort the blocked retrieval")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("whole-path budget did not bound retrieval: %s", elapsed)
	}
	if gen.calls != 0 {
		t.Fatalf("generator must not run once retrieval is cut off, got %d calls", gen.calls)
	}
}
