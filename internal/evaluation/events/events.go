// Package events is the Evaluation Event Publisher of CTX-005 Quality Evaluation.
//
// It owns the CTX-005 event-type naming convention and payload shapes (per
// domain/events.yml: EVT-017 EvaluationQuestionAdded, EVT-018 EvaluationStarted,
// EVT-019 EvaluationCompleted) and builds platform Events for the transactional
// outbox (ADR-0011). Writing them into the outbox in the same transaction as the
// aggregate change is the persistence adapter's responsibility (see pgstore);
// this package is pure construction so it stays infra-free and unit-testable.
package events

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/adverax/codeatlas/internal/evaluation/metrics"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// aggregateType is the AGG-006 aggregate type stamped on every CTX-005 event.
const aggregateType = "EvaluationSet"

// Event type routing keys (subscribers register against these).
const (
	TypeEvaluationQuestionAdded = "evaluation.evaluation_question_added" // EVT-017
	TypeEvaluationStarted       = "evaluation.evaluation_started"        // EVT-018
	TypeEvaluationCompleted     = "evaluation.evaluation_completed"      // EVT-019
)

// QuestionAddedPayload mirrors EVT-017 (domain/events.yml).
type QuestionAddedPayload struct {
	EvaluationSetID string    `json:"evaluation_set_id"`
	QuestionID      string    `json:"question_id"`
	QuestionText    string    `json:"question_text"`
	ExpectedSources []string  `json:"expected_sources"`
	ExpectedFacts   []string  `json:"expected_facts"`
	AddedAt         time.Time `json:"added_at"`
}

// StartedPayload mirrors EVT-018.
type StartedPayload struct {
	EvaluationSetID   string    `json:"evaluation_set_id"`
	RunID             string    `json:"run_id"`
	TriggeredByUserID string    `json:"triggered_by_user_id"`
	QuestionCount     int       `json:"question_count"`
	StartedAt         time.Time `json:"started_at"`
}

// CompletedPayload mirrors EVT-019: the full FR-021 metrics suite. The metrics
// fields are flattened in via the embedded metrics.Metrics JSON tags.
type CompletedPayload struct {
	EvaluationSetID string `json:"evaluation_set_id"`
	RunID           string `json:"run_id"`
	// Partial marks a run where at least one question failed (AC-064): the metrics
	// are computed over the questions that did complete.
	Partial         bool      `json:"partial"`
	metrics.Metrics           // FR-021 metrics, flattened (snake_case JSON tags)
	CompletedAt     time.Time `json:"completed_at"`
}

func newEvent(eventType, aggregateID string, payload any) (platformevents.Event, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return platformevents.Event{}, fmt.Errorf("evaluation/events: marshal %s payload: %w", eventType, err)
	}
	return platformevents.Event{
		EventID:       uuid.NewString(),
		EventType:     eventType,
		EventVersion:  1,
		AggregateType: aggregateType,
		AggregateID:   aggregateID,
		Payload:       b,
		OccurredAt:    time.Now().UTC(),
	}, nil
}

// EvaluationQuestionAdded builds the EVT-017 event.
func EvaluationQuestionAdded(p QuestionAddedPayload) (platformevents.Event, error) {
	return newEvent(TypeEvaluationQuestionAdded, p.EvaluationSetID, p)
}

// EvaluationStarted builds the EVT-018 event. It is only emitted for a non-empty
// set (INV-013); the runner returns ErrEvaluationSetEmpty without emitting it for
// an empty set (AC-062).
func EvaluationStarted(p StartedPayload) (platformevents.Event, error) {
	return newEvent(TypeEvaluationStarted, p.EvaluationSetID, p)
}

// EvaluationCompleted builds the EVT-019 event carrying the full metrics suite
// (AC-061). It is emitted even when some questions failed, with Partial set and
// the metrics computed over the completed questions (AC-064).
func EvaluationCompleted(p CompletedPayload) (platformevents.Event, error) {
	return newEvent(TypeEvaluationCompleted, p.EvaluationSetID, p)
}
