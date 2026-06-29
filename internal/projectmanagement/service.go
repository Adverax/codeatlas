// Package projectmanagement is the CTX-001 Project Management bounded context.
//
// It owns the workspace lifecycle: creating projects (CMD-001), connecting Git
// repositories (CMD-002), configuring exclusion rules (CMD-003) and the LLM data
// policy (CMD-005), and triggering reindexing (CMD-004). The Project aggregate
// (AGG-001) enforces INV-001/INV-002; the Git Host ACL (githost) validates
// repository accessibility (ADR-0001); and every state change publishes its
// domain event into the transactional outbox in the same transaction
// (ADR-0006/0011), from which CTX-002 starts ingestion asynchronously (POL-001/2).
//
// Bounded-context isolation (ADR-0010, NFR-007): this context imports only
// internal/platform and internal/observability; cross-context communication is via
// the outbox/relay.
package projectmanagement

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/adverax/codeatlas/internal/projectmanagement/config"
	pmevents "github.com/adverax/codeatlas/internal/projectmanagement/events"
	"github.com/adverax/codeatlas/internal/projectmanagement/githost"
	"github.com/adverax/codeatlas/internal/projectmanagement/project"
	"github.com/adverax/codeatlas/internal/projectmanagement/repository"
)

// Service is the application service coordinating the CTX-001 command handlers. It
// is the in-process API the HTTP layer calls. Authorization (FR-019) is enforced
// by the HTTP layer before these methods are invoked.
type Service struct {
	repo   Repository
	host   githost.Provider
	cipher repository.Cipher
	logger *slog.Logger
	now    func() time.Time
	newID  func() string
}

// NewService wires the application service. A nil logger defaults to slog.Default.
func NewService(repo Repository, host githost.Provider, cipher repository.Cipher, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		repo:   repo,
		host:   host,
		cipher: cipher,
		logger: logger,
		now:    func() time.Time { return time.Now().UTC() },
		newID:  uuid.NewString,
	}
}

// CreateProjectInput is the CMD-001 input.
type CreateProjectInput struct {
	Name           string
	OrganizationID string
	OwnerUserID    string
}

// CreateProject handles CMD-001: creates a Project and publishes ProjectCreated.
func (s *Service) CreateProject(ctx context.Context, in CreateProjectInput) (project.Project, error) {
	p, err := project.New(s.newID(), in.Name, in.OrganizationID, in.OwnerUserID)
	if err != nil {
		return project.Project{}, toError(err)
	}
	err = s.repo.WithinTx(ctx, func(ctx context.Context, tx Tx) error {
		if err := tx.InsertProject(ctx, p); err != nil {
			return err
		}
		evt, err := pmevents.ProjectCreated(pmevents.ProjectCreatedPayload{
			ProjectID:   p.ID,
			Name:        p.Name,
			OwnerUserID: p.OwnerUserID,
			CreatedAt:   p.CreatedAt,
		})
		if err != nil {
			return err
		}
		return tx.Publish(ctx, evt)
	})
	if err != nil {
		return project.Project{}, toError(err)
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, "project_created",
		slog.String("context", "project_management"),
		slog.String("project_id", p.ID),
		slog.String("organization_id", p.OrganizationID))
	return p, nil
}

// ConnectRepositoryInput is the CMD-002 input.
type ConnectRepositoryInput struct {
	ProjectID     string
	RepositoryURL string
	Token         string
	Branch        string
}

// ConnectRepository handles CMD-002: validates the repository via the Git Host ACL
// (AC-002/AC-003), stores the connection with the PAT encrypted at rest, and
// publishes RepositoryConnected. Per ADR-0006 ingestion is NOT started
// synchronously; CTX-002 starts it off the event (POL-001).
func (s *Service) ConnectRepository(ctx context.Context, in ConnectRepositoryInput) error {
	// Fail closed: if the PAT cipher is unavailable, return 503 encryption_unavailable
	// BEFORE making the external GitHub call so the PAT is never sent over the wire
	// when we cannot encrypt it at rest.
	if _, probeErr := s.cipher.Encrypt([]byte{}); errors.Is(probeErr, repository.ErrCipherUnavailable) {
		return toError(repository.ErrCipherUnavailable)
	}
	// ACL validation (EXT-001). Maps host 404 -> repository_not_found and
	// timeout/5xx -> git_host_unavailable.
	meta, err := s.host.ValidateRepository(ctx, in.RepositoryURL, in.Token)
	if err != nil {
		return toError(err)
	}
	// Use the canonical URL returned by the adapter (no userinfo, no query, no
	// fragment, no path traversal) for everything that is persisted or emitted so
	// the raw caller-supplied value can never leak credentials into the DB or the
	// event stream (NFR-005, SEC-001).
	canonicalURL := meta.CanonicalURL
	branch := in.Branch
	if branch == "" {
		branch = meta.DefaultBranch
	}
	conn, err := repository.NewConnection(in.ProjectID, canonicalURL, branch, in.Token, s.cipher)
	if err != nil {
		return toError(err)
	}

	err = s.repo.WithinTx(ctx, func(ctx context.Context, tx Tx) error {
		p, err := tx.GetProjectForUpdate(ctx, in.ProjectID)
		if err != nil {
			return err
		}
		if err := p.ConnectRepository(canonicalURL); err != nil {
			return toError(err)
		}
		if err := tx.UpdateProject(ctx, p); err != nil {
			return err
		}
		if err := tx.SaveConnection(ctx, conn); err != nil {
			return err
		}
		evt, err := pmevents.RepositoryConnected(pmevents.RepositoryConnectedPayload{
			ProjectID:     in.ProjectID,
			RepositoryURL: canonicalURL,
			Branch:        conn.Branch,
			TokenRef:      conn.TokenRef(),
			ConnectedAt:   conn.ConnectedAt,
		})
		if err != nil {
			return err
		}
		return tx.Publish(ctx, evt)
	})
	if err != nil {
		return toError(err)
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, "repository_connected",
		slog.String("context", "project_management"),
		slog.String("project_id", in.ProjectID),
		slog.String("branch", conn.Branch))
	return nil
}

// ConfigureExclusionRules handles CMD-003: validates the patterns (AC-006) and
// publishes ExclusionRulesConfigured.
func (s *Service) ConfigureExclusionRules(ctx context.Context, projectID string, patterns []string) error {
	rules := config.ExclusionRules{Patterns: patterns}
	if err := rules.Validate(); err != nil {
		return toError(err)
	}
	err := s.repo.WithinTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.GetProjectForUpdate(ctx, projectID); err != nil {
			return err
		}
		if err := tx.SaveExclusionRules(ctx, projectID, rules); err != nil {
			return err
		}
		evt, err := pmevents.ExclusionRulesConfigured(pmevents.ExclusionRulesConfiguredPayload{
			ProjectID:         projectID,
			ExclusionPatterns: rules.Patterns,
			ConfiguredAt:      s.now(),
		})
		if err != nil {
			return err
		}
		return tx.Publish(ctx, evt)
	})
	if err != nil {
		return toError(err)
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, "exclusion_rules_configured",
		slog.String("context", "project_management"),
		slog.String("project_id", projectID),
		slog.Int("pattern_count", len(rules.Patterns)))
	return nil
}

// ConfigureLLMDataPolicy handles CMD-005: validates the policy value (AC-059) and
// publishes LLMDataPolicyConfigured.
func (s *Service) ConfigureLLMDataPolicy(ctx context.Context, projectID, value string) error {
	policy, err := config.ParseLLMDataPolicy(value)
	if err != nil {
		return toError(err)
	}
	err = s.repo.WithinTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.GetProjectForUpdate(ctx, projectID); err != nil {
			return err
		}
		if err := tx.SaveLLMDataPolicy(ctx, projectID, policy); err != nil {
			return err
		}
		evt, err := pmevents.LLMDataPolicyConfigured(pmevents.LLMDataPolicyConfiguredPayload{
			ProjectID:    projectID,
			PolicyValue:  string(policy),
			ConfiguredAt: s.now(),
		})
		if err != nil {
			return err
		}
		return tx.Publish(ctx, evt)
	})
	if err != nil {
		return toError(err)
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, "llm_data_policy_configured",
		slog.String("context", "project_management"),
		slog.String("project_id", projectID),
		slog.String("policy", string(policy)))
	return nil
}

// TriggerReindex handles CMD-004: checks INV-002 (repository connected) and
// publishes ReindexTriggered, off which CTX-002 starts a new IngestionJob
// (POL-002). Returns promptly (202-style); ingestion runs asynchronously.
func (s *Service) TriggerReindex(ctx context.Context, projectID, triggeredByUserID string) error {
	err := s.repo.WithinTx(ctx, func(ctx context.Context, tx Tx) error {
		p, err := tx.GetProjectForUpdate(ctx, projectID)
		if err != nil {
			return err
		}
		if err := p.EnsureCanStartIngestion(); err != nil {
			return toError(err)
		}
		evt, err := pmevents.ReindexTriggered(pmevents.ReindexTriggeredPayload{
			ProjectID:         projectID,
			TriggeredByUserID: triggeredByUserID,
			TriggeredAt:       s.now(),
		})
		if err != nil {
			return err
		}
		return tx.Publish(ctx, evt)
	})
	if err != nil {
		return toError(err)
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, "reindex_triggered",
		slog.String("context", "project_management"),
		slog.String("project_id", projectID))
	return nil
}
