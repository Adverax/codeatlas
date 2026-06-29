//go:build integration

package projectmanagement_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/adverax/codeatlas/internal/platform/migrate"
	pm "github.com/adverax/codeatlas/internal/projectmanagement"
	pmevents "github.com/adverax/codeatlas/internal/projectmanagement/events"
	"github.com/adverax/codeatlas/internal/projectmanagement/project"
)

// TestIntegration_CreateProject_OutboxSameTx verifies that, against a real
// PostgreSQL, the migration applies and that creating a Project plus publishing
// ProjectCreated commit atomically — the event row lands in the outbox in the same
// transaction as the projects row (ADR-0011, no dual write).
func TestIntegration_CreateProject_OutboxSameTx(t *testing.T) {
	dsn := os.Getenv("CODEATLAS_DB_DSN")
	if dsn == "" {
		t.Skip("CODEATLAS_DB_DSN not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	if err := migrate.Up(ctx, pool, nil); err != nil {
		t.Fatalf("migrate up: %v", err)
	}

	repo := pm.NewPgRepository(pool)

	p, err := project.New(uuid.NewString(), "Integration Atlas", "org-int", "user-int")
	if err != nil {
		t.Fatalf("new project: %v", err)
	}

	err = repo.WithinTx(ctx, func(ctx context.Context, tx pm.Tx) error {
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
		t.Fatalf("WithinTx: %v", err)
	}

	// projects row exists.
	got, err := repo.GetProject(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if got.Name != "Integration Atlas" {
		t.Fatalf("project name = %q", got.Name)
	}

	// outbox row landed in the same tx.
	var count int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = $2`,
		p.ID, pmevents.TypeProjectCreated).Scan(&count); err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	if count != 1 {
		t.Fatalf("outbox rows for project = %d, want 1", count)
	}

	// cleanup
	_, _ = pool.Exec(ctx, `DELETE FROM outbox_events WHERE aggregate_id = $1`, p.ID)
	_, _ = pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, p.ID)
}
