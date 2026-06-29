package projectmanagement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	platformevents "github.com/adverax/codeatlas/internal/platform/events"
	"github.com/adverax/codeatlas/internal/projectmanagement/config"
	pmevents "github.com/adverax/codeatlas/internal/projectmanagement/events"
	"github.com/adverax/codeatlas/internal/projectmanagement/project"
	"github.com/adverax/codeatlas/internal/projectmanagement/repository"
)

// PgRepository is the pgx-backed implementation of Repository. It owns the
// projects, repository_connections and project_exclusion_rules tables (migration
// 0003) plus the shared outbox (migration 0002).
type PgRepository struct {
	pool *pgxpool.Pool
}

// NewPgRepository builds a Repository over the shared connection pool.
func NewPgRepository(pool *pgxpool.Pool) *PgRepository {
	return &PgRepository{pool: pool}
}

// WithinTx runs fn in a single transaction (ADR-0011: aggregate change + outbox
// write commit atomically).
func (r *PgRepository) WithinTx(ctx context.Context, fn func(ctx context.Context, tx Tx) error) (err error) {
	pgtx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("projectmanagement: begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = pgtx.Rollback(ctx)
		}
	}()
	if err = fn(ctx, &pgTx{tx: pgtx}); err != nil {
		return err
	}
	if err = pgtx.Commit(ctx); err != nil {
		return fmt.Errorf("projectmanagement: commit tx: %w", err)
	}
	return nil
}

// GetProject reads a project outside a transaction.
func (r *PgRepository) GetProject(ctx context.Context, id string) (project.Project, error) {
	return scanProject(r.pool.QueryRow(ctx, selectProjectSQL, id))
}

// GetLLMDataPolicy reads the configured policy for a project.
func (r *PgRepository) GetLLMDataPolicy(ctx context.Context, projectID string) (config.LLMDataPolicy, error) {
	var v string
	err := r.pool.QueryRow(ctx, `SELECT llm_data_policy FROM projects WHERE id = $1`, projectID).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrProjectNotFound
	}
	if err != nil {
		return "", fmt.Errorf("projectmanagement: get llm policy: %w", err)
	}
	return config.LLMDataPolicy(v), nil
}

// pgTx implements Tx over a pgx.Tx.
type pgTx struct {
	tx pgx.Tx
}

const insertProjectSQL = `
INSERT INTO projects (id, name, organization_id, owner_user_id, repository_url, status, llm_data_policy, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`

func (t *pgTx) InsertProject(ctx context.Context, p project.Project) error {
	_, err := t.tx.Exec(ctx, insertProjectSQL,
		p.ID, p.Name, p.OrganizationID, p.OwnerUserID, p.RepositoryURL,
		string(p.Status), string(config.DefaultLLMDataPolicy), p.CreatedAt, p.UpdatedAt)
	if err != nil {
		return fmt.Errorf("projectmanagement: insert project: %w", err)
	}
	return nil
}

const selectProjectSQL = `
SELECT id, name, organization_id, owner_user_id, repository_url, status, created_at, updated_at
FROM projects WHERE id = $1`

func (t *pgTx) GetProjectForUpdate(ctx context.Context, id string) (project.Project, error) {
	return scanProject(t.tx.QueryRow(ctx, selectProjectSQL+" FOR UPDATE", id))
}

func (t *pgTx) UpdateProject(ctx context.Context, p project.Project) error {
	_, err := t.tx.Exec(ctx,
		`UPDATE projects SET name=$2, repository_url=$3, status=$4, updated_at=$5 WHERE id=$1`,
		p.ID, p.Name, p.RepositoryURL, string(p.Status), p.UpdatedAt)
	if err != nil {
		return fmt.Errorf("projectmanagement: update project: %w", err)
	}
	return nil
}

func (t *pgTx) SaveConnection(ctx context.Context, c repository.Connection) error {
	_, err := t.tx.Exec(ctx, `
INSERT INTO repository_connections (project_id, repository_url, branch, encrypted_token, connected_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (project_id) DO UPDATE
SET repository_url = EXCLUDED.repository_url,
    branch         = EXCLUDED.branch,
    encrypted_token= EXCLUDED.encrypted_token,
    connected_at   = EXCLUDED.connected_at`,
		c.ProjectID, c.RepositoryURL, c.Branch, c.EncryptedToken, c.ConnectedAt)
	if err != nil {
		return fmt.Errorf("projectmanagement: save connection: %w", err)
	}
	return nil
}

func (t *pgTx) SaveExclusionRules(ctx context.Context, projectID string, r config.ExclusionRules) error {
	patterns, err := json.Marshal(r.Patterns)
	if err != nil {
		return fmt.Errorf("projectmanagement: marshal patterns: %w", err)
	}
	_, err = t.tx.Exec(ctx, `
INSERT INTO project_exclusion_rules (project_id, patterns, configured_at)
VALUES ($1, $2, now())
ON CONFLICT (project_id) DO UPDATE
SET patterns = EXCLUDED.patterns, configured_at = now()`,
		projectID, patterns)
	if err != nil {
		return fmt.Errorf("projectmanagement: save exclusion rules: %w", err)
	}
	return nil
}

func (t *pgTx) SaveLLMDataPolicy(ctx context.Context, projectID string, p config.LLMDataPolicy) error {
	tag, err := t.tx.Exec(ctx,
		`UPDATE projects SET llm_data_policy = $2, updated_at = now() WHERE id = $1`,
		projectID, string(p))
	if err != nil {
		return fmt.Errorf("projectmanagement: save llm policy: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrProjectNotFound
	}
	return nil
}

// Publish writes the event into the outbox in this transaction (COMP-006).
func (t *pgTx) Publish(ctx context.Context, e platformevents.Event) error {
	return pmevents.Write(ctx, t.tx, e)
}

// rowScanner abstracts pgx.Row so pool and tx queries share scanProject.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanProject(row rowScanner) (project.Project, error) {
	var (
		id, name, org, owner, repoURL, status string
		createdAt, updatedAt                  time.Time
	)
	err := row.Scan(&id, &name, &org, &owner, &repoURL, &status, &createdAt, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return project.Project{}, ErrProjectNotFound
	}
	if err != nil {
		return project.Project{}, fmt.Errorf("projectmanagement: scan project: %w", err)
	}
	// completed-job witness is not persisted by this card (set by ingestion
	// status feedback in a later card); rehydrate without it.
	return project.Rehydrate(id, name, org, owner, repoURL, project.Status(status), nil, createdAt, updatedAt), nil
}
