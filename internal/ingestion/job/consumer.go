package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// Trigger event routing keys consumed from the outbox relay (ADR-0011). These
// are CTX-001's published event types; they are referenced by their stable
// string value (not by importing CTX-001 — NFR-007).
const (
	typeRepositoryConnected = "project.repository_connected" // EVT-002 → POL-001
	typeReindexTriggered    = "project.reindex_triggered"    // EVT-004 → POL-002
)

// jobNamespace derives a deterministic job id from a trigger event id so that an
// at-least-once-redelivered trigger maps to the SAME job id on every attempt.
// Combined with the Store's TriggerEventID uniqueness this makes consumption
// idempotent: a duplicate trigger never starts a second job.
var jobNamespace = uuid.MustParse("6f1c4e2a-9b3d-4f7a-8c2e-1a2b3c4d5e6f")

// repositoryConnectedPayload is a minimal view of EVT-002 — only the secret-free
// fields ingestion needs. token_ref is opaque; the secret is resolved later via
// the platform credential seam.
type repositoryConnectedPayload struct {
	ProjectID     string `json:"project_id"`
	RepositoryURL string `json:"repository_url"`
	Branch        string `json:"branch"`
	TokenRef      string `json:"token_ref"`
}

// reindexTriggeredPayload is a minimal view of EVT-004.
type reindexTriggeredPayload struct {
	ProjectID string `json:"project_id"`
}

// Consumer is the Ingestion Orchestrator's event-consumption front (COMP-007):
// it reacts to RepositoryConnected (POL-001) and ReindexTriggered (POL-002) by
// creating an IngestionJob and enqueuing it for a worker. It is idempotent.
type Consumer struct {
	store       Store
	queue       Queue
	connections ConnectionResolver
	now         func() time.Time
	logger      *slog.Logger
}

// NewConsumer builds a Consumer. connections resolves repo coordinates for a
// reindex trigger (which carries only project_id); a nil Now defaults to
// time.Now().UTC().
func NewConsumer(store Store, q Queue, connections ConnectionResolver, now func() time.Time, logger *slog.Logger) *Consumer {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Consumer{store: store, queue: q, connections: connections, now: now, logger: logger}
}

// Register subscribes the consumer's handlers on the outbox relay. The relay's
// Subscribe takes an events.Handler — both handlers are idempotent so the relay's
// at-least-once delivery is safe.
func (c *Consumer) Register(sub interface {
	Subscribe(eventType string, h platformevents.Handler)
}) {
	sub.Subscribe(typeRepositoryConnected, c.HandleRepositoryConnected)
	sub.Subscribe(typeReindexTriggered, c.HandleReindexTriggered)
}

// HandleRepositoryConnected implements POL-001: start an IngestionJob when a
// repository is connected. Idempotent on the event id.
func (c *Consumer) HandleRepositoryConnected(ctx context.Context, e platformevents.Event) error {
	var p repositoryConnectedPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return fmt.Errorf("consumer: decode RepositoryConnected: %w", err)
	}
	if p.ProjectID == "" {
		return fmt.Errorf("consumer: RepositoryConnected missing project_id")
	}
	return c.startJob(ctx, e.EventID, NewParams{
		ProjectID:      p.ProjectID,
		TriggerEventID: e.EventID,
		TriggerReason:  TriggerRepositoryConnected,
		RepositoryURL:  p.RepositoryURL,
		Branch:         p.Branch,
		TokenRef:       p.TokenRef,
	})
}

// HandleReindexTriggered implements POL-002: start a fresh IngestionJob on a
// reindex. The trigger carries only project_id, so the repository coordinates are
// resolved via the connection port. Idempotent on the event id.
func (c *Consumer) HandleReindexTriggered(ctx context.Context, e platformevents.Event) error {
	var p reindexTriggeredPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return fmt.Errorf("consumer: decode ReindexTriggered: %w", err)
	}
	if p.ProjectID == "" {
		return fmt.Errorf("consumer: ReindexTriggered missing project_id")
	}
	params := NewParams{
		ProjectID:      p.ProjectID,
		TriggerEventID: e.EventID,
		TriggerReason:  TriggerReindexTriggered,
	}
	if c.connections != nil {
		conn, err := c.connections.Resolve(ctx, p.ProjectID)
		if err != nil {
			return fmt.Errorf("consumer: resolve connection for reindex: %w", err)
		}
		params.RepositoryURL = conn.RepositoryURL
		params.Branch = conn.Branch
		params.TokenRef = conn.TokenRef
	}
	return c.startJob(ctx, e.EventID, params)
}

// startJob creates the job idempotently and enqueues it. A duplicate trigger
// (ErrDuplicateTrigger) is not an error: the job already exists; we still ensure
// it is enqueued (the enqueue is itself idempotent) to recover from a crash
// between create and enqueue.
func (c *Consumer) startJob(ctx context.Context, triggerEventID string, params NewParams) error {
	params.ID = deterministicJobID(triggerEventID)
	params.Now = c.now()

	j, err := New(params)
	if err != nil {
		return fmt.Errorf("consumer: build job: %w", err)
	}

	switch err := c.store.CreateJob(ctx, &j); {
	case err == nil:
		c.logger.Info("ingestion job created",
			slog.String("job_id", j.ID()),
			slog.String("project_id", j.ProjectID()),
			slog.String("trigger", string(j.TriggerReason())))
	case errors.Is(err, ErrDuplicateTrigger):
		c.logger.Debug("ingestion job already exists for trigger; ensuring enqueued",
			slog.String("job_id", j.ID()))
	default:
		return fmt.Errorf("consumer: create job: %w", err)
	}

	if err := c.queue.Enqueue(ctx, j.ID()); err != nil {
		return fmt.Errorf("consumer: enqueue job: %w", err)
	}
	return nil
}

func deterministicJobID(triggerEventID string) string {
	return uuid.NewSHA1(jobNamespace, []byte(triggerEventID)).String()
}
