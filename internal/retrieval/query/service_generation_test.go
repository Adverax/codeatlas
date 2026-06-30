package query

import (
	"context"
	"errors"
	"testing"

	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// fakeGen is a scriptable Generator for service-level wiring tests.
type fakeGen struct {
	answer Answer
	err    error
	calls  int
	gotIn  GenerateInput
}

func (f *fakeGen) Generate(_ context.Context, in GenerateInput) (Answer, error) {
	f.calls++
	f.gotIn = in
	if f.err != nil {
		return Answer{}, f.err
	}
	return f.answer, nil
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
