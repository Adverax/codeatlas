// Package set holds the EvaluationSet aggregate (AGG-006, COMP-027 Evaluation Set
// Manager) of the CTX-005 Quality Evaluation bounded context.
//
// An EvaluationSet is a project-scoped dataset of test questions, each carrying
// the expected source references and expected answer facts the RAG pipeline is
// graded against. The aggregate owns and enforces its own invariants:
//
//   - INV-013: an EvaluationSet must contain at least one EvaluationQuestion
//     before a run may be started (EnsureRunnable, AC-062).
//   - INV-014: each EvaluationQuestion must carry at least one expected_source —
//     a file path or document/chunk reference — so retrieval precision and
//     citation accuracy can be measured (NewQuestion / AddQuestion, AC-090).
//
// The aggregate is pure domain logic — no persistence, no transport — so its
// invariants can be exercised by property tests without infrastructure.
package set

import (
	"errors"
	"strings"
	"time"
)

// MinimumRecommendedQuestions is the MVP-minimum dataset size (architecture
// §21.4): an evaluation set is recommended to hold at least this many questions
// for the metrics to be statistically meaningful (AC-063). It is advisory — the
// hard run precondition is INV-013 (a non-empty set, see EnsureRunnable).
const MinimumRecommendedQuestions = 30

// Error is a domain error carrying the API error code and HTTP status the
// application/transport layer maps it to, so the mapping lives with the rule it
// expresses rather than being re-derived at the boundary.
type Error struct {
	Code    string
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// Domain errors. Callers (and any HTTP surface) map these via Code/Status.
var (
	// ErrEvaluationSetEmpty is INV-013: a run was requested on a set with no
	// questions. Surfaced as 409 evaluation_set_empty (AC-062).
	ErrEvaluationSetEmpty = &Error{
		Code:    "evaluation_set_empty",
		Status:  409,
		Message: "evaluation set must contain at least one question before a run",
	}
	// ErrExpectedSourceRequired is INV-014: a question was added without any
	// expected source. Surfaced as 422 expected_source_required (AC-090).
	ErrExpectedSourceRequired = &Error{
		Code:    "expected_source_required",
		Status:  422,
		Message: "each evaluation question requires at least one expected source",
	}
	// ErrProjectRequired rejects a set with no owning project (project scope).
	ErrProjectRequired = &Error{
		Code:    "project_required",
		Status:  422,
		Message: "evaluation set requires a project_id",
	}
	// ErrNameRequired rejects a set with a blank name.
	ErrNameRequired = &Error{
		Code:    "name_required",
		Status:  422,
		Message: "evaluation set requires a name",
	}
	// ErrQuestionPromptRequired rejects a question with a blank prompt.
	ErrQuestionPromptRequired = &Error{
		Code:    "question_prompt_required",
		Status:  422,
		Message: "evaluation question requires a non-empty prompt",
	}
)

// Code returns the API error code for err when it is (or wraps) a domain Error,
// and ("", false) otherwise.
func Code(err error) (string, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Code, true
	}
	return "", false
}

// SourceKind classifies an expected source reference.
type SourceKind string

const (
	// SourceFile is a file-path reference (e.g. "internal/foo/bar.go").
	SourceFile SourceKind = "file"
	// SourceChunk is a chunk/document reference (e.g. a chunk UUID).
	SourceChunk SourceKind = "chunk"
)

// ExpectedSource is a single reference the answer to a question is expected to be
// grounded in: a file path or a chunk/document reference (INV-014).
type ExpectedSource struct {
	Kind      SourceKind
	Reference string
}

func (s ExpectedSource) valid() bool { return strings.TrimSpace(s.Reference) != "" }

// FileSource is a convenience constructor for a file-path expected source.
func FileSource(path string) ExpectedSource {
	return ExpectedSource{Kind: SourceFile, Reference: strings.TrimSpace(path)}
}

// ChunkSource is a convenience constructor for a chunk-reference expected source.
func ChunkSource(ref string) ExpectedSource {
	return ExpectedSource{Kind: SourceChunk, Reference: strings.TrimSpace(ref)}
}

// Question is an EvaluationQuestion: a prompt plus the ground truth it is graded
// against. expectedSources is unexported so the INV-014 guarantee (always >=1
// valid source) cannot be broken after construction.
type Question struct {
	ID     string
	Prompt string
	// ExpectedFacts are the answer claims a correct answer is expected to assert
	// (used for groundedness / hallucination scoring). May be empty.
	ExpectedFacts []string
	// ExpectsNoAnswer marks a question whose correct behaviour is to abstain
	// ("insufficient evidence"); it feeds no_answer_accuracy. A question may both
	// carry expected sources (for provenance) and expect abstention.
	ExpectsNoAnswer bool

	expectedSources []ExpectedSource
}

// NewQuestion constructs a Question, enforcing INV-014: at least one non-blank
// expected source is required, else ErrExpectedSourceRequired (AC-090). Blank
// sources are dropped; the prompt must be non-empty.
func NewQuestion(id, prompt string, expected []ExpectedSource, opts ...QuestionOption) (Question, error) {
	q := Question{
		ID:     strings.TrimSpace(id),
		Prompt: strings.TrimSpace(prompt),
	}
	if q.Prompt == "" {
		return Question{}, ErrQuestionPromptRequired
	}
	for _, s := range expected {
		if s.valid() {
			q.expectedSources = append(q.expectedSources, ExpectedSource{
				Kind:      s.Kind,
				Reference: strings.TrimSpace(s.Reference),
			})
		}
	}
	if len(q.expectedSources) == 0 {
		return Question{}, ErrExpectedSourceRequired
	}
	for _, o := range opts {
		o(&q)
	}
	return q, nil
}

// QuestionOption tunes an optional Question field at construction.
type QuestionOption func(*Question)

// WithExpectedFacts sets the expected answer facts for groundedness scoring.
func WithExpectedFacts(facts ...string) QuestionOption {
	return func(q *Question) { q.ExpectedFacts = append([]string(nil), facts...) }
}

// WithNoAnswerExpected marks the question as one the pipeline should abstain on.
func WithNoAnswerExpected() QuestionOption {
	return func(q *Question) { q.ExpectsNoAnswer = true }
}

// ExpectedSources returns a copy of the question's expected sources (INV-014:
// always at least one). The copy prevents callers from mutating the witness.
func (q Question) ExpectedSources() []ExpectedSource {
	out := make([]ExpectedSource, len(q.expectedSources))
	copy(out, q.expectedSources)
	return out
}

// ExpectedSourceRefs returns just the reference strings of the expected sources,
// the form the metrics calculator compares retrieved/cited sources against.
func (q Question) ExpectedSourceRefs() []string {
	out := make([]string, len(q.expectedSources))
	for i, s := range q.expectedSources {
		out[i] = s.Reference
	}
	return out
}

// EvaluationSet is the AGG-006 aggregate root: a project-scoped dataset of
// evaluation questions.
type EvaluationSet struct {
	ID        string
	ProjectID string
	Name      string
	CreatedAt time.Time
	UpdatedAt time.Time

	questions []Question
}

// New constructs an empty EvaluationSet, enforcing the identity invariants. A
// new set holds no questions and is therefore not yet runnable (INV-013).
func New(id, projectID, name string) (EvaluationSet, error) {
	now := time.Now().UTC()
	s := EvaluationSet{
		ID:        strings.TrimSpace(id),
		ProjectID: strings.TrimSpace(projectID),
		Name:      strings.TrimSpace(name),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if s.ProjectID == "" {
		return EvaluationSet{}, ErrProjectRequired
	}
	if s.Name == "" {
		return EvaluationSet{}, ErrNameRequired
	}
	return s, nil
}

// Rehydrate rebuilds an EvaluationSet from persisted state. The questions must
// already satisfy INV-014 (they were validated on the way in); they are taken
// as-is.
func Rehydrate(id, projectID, name string, questions []Question, createdAt, updatedAt time.Time) EvaluationSet {
	return EvaluationSet{
		ID:        id,
		ProjectID: projectID,
		Name:      name,
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
		questions: append([]Question(nil), questions...),
	}
}

// AddQuestion appends a question, re-checking INV-014 defensively so the
// aggregate can never hold a question without an expected source even if a
// caller hand-builds a Question. Use AddEvaluationQuestion for the command path.
func (s *EvaluationSet) AddQuestion(q Question) error {
	if strings.TrimSpace(q.Prompt) == "" {
		return ErrQuestionPromptRequired
	}
	if len(q.expectedSources) == 0 {
		return ErrExpectedSourceRequired
	}
	s.questions = append(s.questions, q)
	s.touch()
	return nil
}

// AddEvaluationQuestion is the CMD-011 command path: it constructs and appends a
// question in one step, enforcing INV-014 (AC-090).
func (s *EvaluationSet) AddEvaluationQuestion(id, prompt string, expected []ExpectedSource, opts ...QuestionOption) (Question, error) {
	q, err := NewQuestion(id, prompt, expected, opts...)
	if err != nil {
		return Question{}, err
	}
	s.questions = append(s.questions, q)
	s.touch()
	return q, nil
}

// Questions returns a copy of the set's questions.
func (s EvaluationSet) Questions() []Question {
	out := make([]Question, len(s.questions))
	copy(out, s.questions)
	return out
}

// QuestionCount reports how many questions the set holds.
func (s EvaluationSet) QuestionCount() int { return len(s.questions) }

// EnsureRunnable enforces INV-013: a run may start only when the set is
// non-empty, else ErrEvaluationSetEmpty (AC-062). EvaluationStarted must not be
// emitted when this returns an error.
func (s EvaluationSet) EnsureRunnable() error {
	if len(s.questions) == 0 {
		return ErrEvaluationSetEmpty
	}
	return nil
}

func (s *EvaluationSet) touch() { s.UpdatedAt = time.Now().UTC() }
