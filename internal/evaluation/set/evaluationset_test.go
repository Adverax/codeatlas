package set

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/quick"
)

func mustSet(t *testing.T) EvaluationSet {
	t.Helper()
	s, err := New("set-1", "proj-1", "Golden questions")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestNew_Validation(t *testing.T) {
	tests := []struct {
		name    string
		project string
		setName string
		wantErr error
	}{
		{"ok", "proj", "name", nil},
		{"missing project", "  ", "name", ErrProjectRequired},
		{"missing name", "proj", "   ", ErrNameRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New("id", tt.project, tt.setName)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// AC-090 / INV-014: AddEvaluationQuestion with an empty expected_sources list is
// rejected with the expected_source_required code and no question is added.
func TestEvaluationQuestion_RequiresAtLeastOneExpectedSource(t *testing.T) {
	s := mustSet(t)

	_, err := s.AddEvaluationQuestion("q-1", "What does Foo do?", nil)
	if !errors.Is(err, ErrExpectedSourceRequired) {
		t.Fatalf("empty sources: err = %v, want ErrExpectedSourceRequired", err)
	}
	if code, ok := Code(err); !ok || code != "expected_source_required" {
		t.Fatalf("Code = %q, %v; want expected_source_required,true", code, ok)
	}
	var de *Error
	if !errors.As(err, &de) || de.Status != 422 {
		t.Fatalf("want 422 domain error, got %#v", err)
	}
	if s.QuestionCount() != 0 {
		t.Fatalf("question was added despite INV-014 violation: count=%d", s.QuestionCount())
	}

	// Whitespace-only references are dropped and still trip INV-014.
	_, err = s.AddEvaluationQuestion("q-1", "q", []ExpectedSource{FileSource("   ")})
	if !errors.Is(err, ErrExpectedSourceRequired) {
		t.Fatalf("blank source: err = %v, want ErrExpectedSourceRequired", err)
	}

	// A valid source is accepted.
	q, err := s.AddEvaluationQuestion("q-1", "q", []ExpectedSource{FileSource("internal/foo.go")})
	if err != nil {
		t.Fatalf("valid question rejected: %v", err)
	}
	if len(q.ExpectedSources()) != 1 || s.QuestionCount() != 1 {
		t.Fatalf("expected 1 source / 1 question, got %d / %d", len(q.ExpectedSources()), s.QuestionCount())
	}
}

// INV-013 / AC-062: a run may not start on an empty set; EnsureRunnable returns
// the evaluation_set_empty (409) error. After adding a question it succeeds.
func TestEvaluationSet_EmptySetNotRunnable(t *testing.T) {
	s := mustSet(t)

	err := s.EnsureRunnable()
	if !errors.Is(err, ErrEvaluationSetEmpty) {
		t.Fatalf("empty set: err = %v, want ErrEvaluationSetEmpty", err)
	}
	if code, ok := Code(err); !ok || code != "evaluation_set_empty" {
		t.Fatalf("Code = %q, %v; want evaluation_set_empty,true", code, ok)
	}
	var de *Error
	if !errors.As(err, &de) || de.Status != 409 {
		t.Fatalf("want 409 domain error, got %#v", err)
	}

	if _, err := s.AddEvaluationQuestion("q-1", "q", []ExpectedSource{FileSource("a.go")}); err != nil {
		t.Fatalf("AddEvaluationQuestion: %v", err)
	}
	if err := s.EnsureRunnable(); err != nil {
		t.Fatalf("non-empty set should be runnable, got %v", err)
	}
}

// AC-063: a set with exactly the MVP minimum number of questions is runnable.
func TestEvaluationSet_AcceptsMinimumQuestionCount(t *testing.T) {
	s := mustSet(t)
	for i := 0; i < MinimumRecommendedQuestions; i++ {
		_, err := s.AddEvaluationQuestion(
			fmt.Sprintf("q-%d", i), fmt.Sprintf("question %d", i),
			[]ExpectedSource{FileSource(fmt.Sprintf("file_%d.go", i))})
		if err != nil {
			t.Fatalf("add question %d: %v", i, err)
		}
	}
	if s.QuestionCount() != MinimumRecommendedQuestions {
		t.Fatalf("count = %d, want %d", s.QuestionCount(), MinimumRecommendedQuestions)
	}
	if err := s.EnsureRunnable(); err != nil {
		t.Fatalf("EnsureRunnable: %v", err)
	}
}

// AddQuestion defends INV-014 even when a hand-built Question is passed.
func TestAddQuestion_DefendsInvariant(t *testing.T) {
	s := mustSet(t)
	if err := s.AddQuestion(Question{ID: "x", Prompt: "no sources"}); !errors.Is(err, ErrExpectedSourceRequired) {
		t.Fatalf("AddQuestion with no sources: err = %v, want ErrExpectedSourceRequired", err)
	}
	if err := s.AddQuestion(Question{ID: "x", Prompt: "   "}); !errors.Is(err, ErrQuestionPromptRequired) {
		t.Fatalf("AddQuestion blank prompt: err = %v, want ErrQuestionPromptRequired", err)
	}
}

// Property test for INV-014: NewQuestion succeeds iff at least one supplied
// expected source has a non-blank reference; on success the question always holds
// >=1 source, and on failure none is created.
func TestProperty_INV014_QuestionNeedsExpectedSource(t *testing.T) {
	f := func(prompt string, refs []string) bool {
		if strings.TrimSpace(prompt) == "" {
			prompt = "non-empty" // isolate the property to expected_sources
		}
		expected := make([]ExpectedSource, len(refs))
		hasValid := false
		for i, r := range refs {
			expected[i] = FileSource(r)
			if strings.TrimSpace(r) != "" {
				hasValid = true
			}
		}
		q, err := NewQuestion("id", prompt, expected)
		if hasValid {
			return err == nil && len(q.expectedSources) >= 1
		}
		return errors.Is(err, ErrExpectedSourceRequired)
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
}

// Property test for INV-013: EnsureRunnable succeeds exactly when the set holds
// at least one question.
func TestProperty_INV013_RunnableNeedsQuestion(t *testing.T) {
	f := func(n uint8) bool {
		count := int(n % 5) // 0..4 questions
		s, err := New("id", "proj", "name")
		if err != nil {
			return false
		}
		for i := 0; i < count; i++ {
			if _, err := s.AddEvaluationQuestion(
				fmt.Sprintf("q-%d", i), "q", []ExpectedSource{FileSource("f.go")}); err != nil {
				return false
			}
		}
		err = s.EnsureRunnable()
		if count == 0 {
			return errors.Is(err, ErrEvaluationSetEmpty)
		}
		return err == nil
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
}
