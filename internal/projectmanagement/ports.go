package projectmanagement

import (
	"context"

	platformevents "github.com/adverax/codeatlas/internal/platform/events"
	"github.com/adverax/codeatlas/internal/projectmanagement/config"
	"github.com/adverax/codeatlas/internal/projectmanagement/project"
	"github.com/adverax/codeatlas/internal/projectmanagement/repository"
)

// Repository is the persistence + outbox unit-of-work port for CTX-001. WithinTx
// runs fn inside a single database transaction; every aggregate write and the
// outbox event publication (ADR-0011) commit atomically — there is no dual write.
type Repository interface {
	// WithinTx executes fn in one transaction, committing on success and rolling
	// back on any error.
	WithinTx(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error
	// GetProject reads a project outside a transaction.
	GetProject(ctx context.Context, id string) (project.Project, error)
	// GetLLMDataPolicy reads the configured LLM data policy for a project.
	GetLLMDataPolicy(ctx context.Context, projectID string) (config.LLMDataPolicy, error)
}

// Tx is the transactional handle exposing aggregate writes and event publication.
// All methods participate in the enclosing WithinTx transaction.
type Tx interface {
	InsertProject(ctx context.Context, p project.Project) error
	// GetProjectForUpdate loads a project for mutation, returning ErrProjectNotFound
	// when it does not exist.
	GetProjectForUpdate(ctx context.Context, id string) (project.Project, error)
	UpdateProject(ctx context.Context, p project.Project) error
	SaveConnection(ctx context.Context, c repository.Connection) error
	SaveExclusionRules(ctx context.Context, projectID string, r config.ExclusionRules) error
	SaveLLMDataPolicy(ctx context.Context, projectID string, p config.LLMDataPolicy) error
	// Publish writes a domain event into the outbox in this transaction (COMP-006).
	Publish(ctx context.Context, e platformevents.Event) error
}
