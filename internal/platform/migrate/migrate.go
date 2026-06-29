// Package migrate is the application-managed schema migration mechanism invoked
// by `codeatlas migrate up|down` (ADR-0010: a single binary owns the one shared
// schema). Migrations are embedded SQL files applied in version order inside a
// transaction each, with applied versions tracked in schema_migrations.
package migrate

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Migration is a single ordered schema change with paired up/down SQL.
type Migration struct {
	Version int
	Name    string
	Up      string
	Down    string
}

const schemaMigrationsDDL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    BIGINT      PRIMARY KEY,
    name       TEXT        NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`

// Load parses and returns the embedded migrations sorted ascending by version.
// It is pure (no DB) and is exercised directly by unit tests.
func Load() ([]Migration, error) {
	return parse(migrationFS)
}

func parse(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, "migrations")
	if err != nil {
		return nil, fmt.Errorf("migrate: read migrations dir: %w", err)
	}

	byVersion := make(map[int]*Migration)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		version, label, direction, err := parseName(name)
		if err != nil {
			return nil, err
		}
		body, err := fs.ReadFile(fsys, "migrations/"+name)
		if err != nil {
			return nil, fmt.Errorf("migrate: read %s: %w", name, err)
		}
		m, ok := byVersion[version]
		if !ok {
			m = &Migration{Version: version, Name: label}
			byVersion[version] = m
		}
		switch direction {
		case "up":
			m.Up = string(body)
		case "down":
			m.Down = string(body)
		}
	}

	out := make([]Migration, 0, len(byVersion))
	for _, m := range byVersion {
		if m.Up == "" {
			return nil, fmt.Errorf("migrate: version %d (%s) has no up migration", m.Version, m.Name)
		}
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// parseName splits "<version>_<label>.(up|down).sql".
func parseName(filename string) (version int, label, direction string, err error) {
	base := strings.TrimSuffix(filename, ".sql")
	dot := strings.LastIndex(base, ".")
	if dot < 0 {
		return 0, "", "", fmt.Errorf("migrate: bad migration name %q (want <v>_<name>.up|down.sql)", filename)
	}
	direction = base[dot+1:]
	if direction != "up" && direction != "down" {
		return 0, "", "", fmt.Errorf("migrate: bad direction %q in %q", direction, filename)
	}
	stem := base[:dot]
	us := strings.Index(stem, "_")
	if us <= 0 {
		return 0, "", "", fmt.Errorf("migrate: missing version prefix in %q", filename)
	}
	version, err = strconv.Atoi(stem[:us])
	if err != nil {
		return 0, "", "", fmt.Errorf("migrate: bad version in %q: %w", filename, err)
	}
	return version, stem[us+1:], direction, nil
}

// Up applies all migrations not yet recorded in schema_migrations, each in its
// own transaction, in ascending version order.  Concurrent invocations are
// serialised via a PostgreSQL session advisory lock.
func Up(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	migrations, err := Load()
	if err != nil {
		return err
	}
	return withAdvisoryLock(ctx, pool, func() error {
		if _, err := pool.Exec(ctx, schemaMigrationsDDL); err != nil {
			return fmt.Errorf("migrate: ensure schema_migrations: %w", err)
		}
		applied, err := appliedVersions(ctx, pool)
		if err != nil {
			return err
		}

		count := 0
		for _, m := range migrations {
			if _, done := applied[m.Version]; done {
				continue
			}
			if err := runInTx(ctx, pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, m.Up); err != nil {
					return fmt.Errorf("apply up: %w", err)
				}
				_, err := tx.Exec(ctx,
					`INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`,
					m.Version, m.Name)
				return err
			}); err != nil {
				return fmt.Errorf("migrate up %d_%s: %w", m.Version, m.Name, err)
			}
			logger.Info("migration applied", slog.Int("version", m.Version), slog.String("name", m.Name))
			count++
		}
		logger.Info("migrate up complete", slog.Int("applied", count))
		return nil
	})
}

// Down reverts the single most recently applied migration.  Concurrent
// invocations are serialised via a PostgreSQL session advisory lock.
func Down(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	migrations, err := Load()
	if err != nil {
		return err
	}
	byVersion := make(map[int]Migration, len(migrations))
	for _, m := range migrations {
		byVersion[m.Version] = m
	}

	return withAdvisoryLock(ctx, pool, func() error {
		var version int
		err := pool.QueryRow(ctx,
			`SELECT version FROM schema_migrations ORDER BY version DESC LIMIT 1`).Scan(&version)
		if err != nil {
			if err == pgx.ErrNoRows {
				logger.Info("migrate down: nothing to revert")
				return nil
			}
			return fmt.Errorf("migrate: read latest version: %w", err)
		}

		m, ok := byVersion[version]
		if !ok {
			return fmt.Errorf("migrate: applied version %d has no embedded migration", version)
		}
		if m.Down == "" {
			return fmt.Errorf("migrate: version %d (%s) has no down migration", m.Version, m.Name)
		}

		if err := runInTx(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, m.Down); err != nil {
				return fmt.Errorf("apply down: %w", err)
			}
			_, err := tx.Exec(ctx, `DELETE FROM schema_migrations WHERE version = $1`, m.Version)
			return err
		}); err != nil {
			return fmt.Errorf("migrate down %d_%s: %w", m.Version, m.Name, err)
		}
		logger.Info("migration reverted", slog.Int("version", m.Version), slog.String("name", m.Name))
		return nil
	})
}

func appliedVersions(ctx context.Context, pool *pgxpool.Pool) (map[int]struct{}, error) {
	rows, err := pool.Query(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("migrate: read applied versions: %w", err)
	}
	defer rows.Close()

	applied := make(map[int]struct{})
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("migrate: scan version: %w", err)
		}
		applied[v] = struct{}{}
	}
	return applied, rows.Err()
}

// migrateLockKey is a fixed PostgreSQL session advisory lock key that serialises
// concurrent migrate up/down invocations (two processes racing on version PK).
const migrateLockKey int64 = 5432109876

// withAdvisoryLock acquires pg_advisory_lock on a dedicated connection (so the
// session-level lock is tied to that connection for the full duration), calls fn,
// then releases the lock.  The unlock always uses context.Background() so it
// succeeds even if the caller context was cancelled during fn.
func withAdvisoryLock(ctx context.Context, pool *pgxpool.Pool, fn func() error) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate: acquire connection for advisory lock: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrateLockKey); err != nil {
		return fmt.Errorf("migrate: pg_advisory_lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, migrateLockKey)
	}()

	return fn()
}

func runInTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) (err error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
