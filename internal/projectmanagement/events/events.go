// Package events is the Project Event Publisher (COMP-006) of CTX-001.
//
// It owns the CTX-001 event-type naming convention and payload shapes, and writes
// events into the transactional outbox in the SAME database transaction as the
// aggregate state change (ADR-0006, ADR-0011) — eliminating the dual-write
// problem. CTX-002 (Ingestion) auto-starts an IngestionJob off RepositoryConnected
// (POL-001) and ReindexTriggered (POL-002); CTX-006 consumes the lifecycle events
// for telemetry.
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// aggregateType is the AGG-001 aggregate type stamped on every CTX-001 event.
const aggregateType = "Project"

// Event type routing keys (subscribers register against these).
const (
	TypeProjectCreated           = "project.project_created"            // EVT-001
	TypeRepositoryConnected      = "project.repository_connected"       // EVT-002
	TypeExclusionRulesConfigured = "project.exclusion_rules_configured" // EVT-003
	TypeReindexTriggered         = "project.reindex_triggered"          // EVT-004
	TypeLLMDataPolicyConfigured  = "project.llm_data_policy_configured" // EVT-005
)

// Payload shapes follow domain/events.yml. Secret material (the PAT) is never
// included — RepositoryConnected carries only an opaque token_ref.

type ProjectCreatedPayload struct {
	ProjectID   string    `json:"project_id"`
	Name        string    `json:"name"`
	OwnerUserID string    `json:"owner_user_id"`
	CreatedAt   time.Time `json:"created_at"`
}

type RepositoryConnectedPayload struct {
	ProjectID     string    `json:"project_id"`
	RepositoryURL string    `json:"repository_url"`
	Branch        string    `json:"branch"`
	TokenRef      string    `json:"token_ref"`
	ConnectedAt   time.Time `json:"connected_at"`
}

type ExclusionRulesConfiguredPayload struct {
	ProjectID         string    `json:"project_id"`
	ExclusionPatterns []string  `json:"exclusion_patterns"`
	ConfiguredAt      time.Time `json:"configured_at"`
}

type ReindexTriggeredPayload struct {
	ProjectID         string    `json:"project_id"`
	TriggeredByUserID string    `json:"triggered_by_user_id"`
	TriggeredAt       time.Time `json:"triggered_at"`
}

type LLMDataPolicyConfiguredPayload struct {
	ProjectID    string    `json:"project_id"`
	PolicyValue  string    `json:"policy_value"`
	ConfiguredAt time.Time `json:"configured_at"`
}

func newEvent(eventType, projectID string, payload any) (platformevents.Event, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return platformevents.Event{}, fmt.Errorf("events: marshal %s payload: %w", eventType, err)
	}
	return platformevents.Event{
		EventID:       uuid.NewString(),
		EventType:     eventType,
		EventVersion:  1,
		AggregateType: aggregateType,
		AggregateID:   projectID,
		Payload:       b,
		OccurredAt:    time.Now().UTC(),
	}, nil
}

// ProjectCreated builds the EVT-001 event.
func ProjectCreated(p ProjectCreatedPayload) (platformevents.Event, error) {
	return newEvent(TypeProjectCreated, p.ProjectID, p)
}

// RepositoryConnected builds the EVT-002 event (POL-001 auto-starts ingestion).
func RepositoryConnected(p RepositoryConnectedPayload) (platformevents.Event, error) {
	return newEvent(TypeRepositoryConnected, p.ProjectID, p)
}

// ExclusionRulesConfigured builds the EVT-003 event.
func ExclusionRulesConfigured(p ExclusionRulesConfiguredPayload) (platformevents.Event, error) {
	return newEvent(TypeExclusionRulesConfigured, p.ProjectID, p)
}

// ReindexTriggered builds the EVT-004 event (POL-002 auto-starts ingestion).
func ReindexTriggered(p ReindexTriggeredPayload) (platformevents.Event, error) {
	return newEvent(TypeReindexTriggered, p.ProjectID, p)
}

// LLMDataPolicyConfigured builds the EVT-005 event.
func LLMDataPolicyConfigured(p LLMDataPolicyConfiguredPayload) (platformevents.Event, error) {
	return newEvent(TypeLLMDataPolicyConfigured, p.ProjectID, p)
}

// Write persists a CTX-001 event into the outbox within the caller's transaction
// (ADR-0011). This is the COMP-006 same-transaction guarantee: the event row and
// the aggregate change commit atomically.
func Write(ctx context.Context, tx pgx.Tx, e platformevents.Event) error {
	return platformevents.Write(ctx, tx, e)
}
