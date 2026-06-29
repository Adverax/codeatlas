// Command codeatlas is the single deployable binary for the codeatlas modular
// monolith (ADR-0010). It dispatches to one of three subcommands:
//
//	codeatlas serve         # run the HTTP API server
//	codeatlas worker        # run the background job runner (outbox relay)
//	codeatlas migrate up    # apply database migrations
//	codeatlas migrate down  # revert the last database migration
//
// All subcommands share the same env/YAML configuration (internal/platform/config).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/adverax/codeatlas/app/server"
	"github.com/adverax/codeatlas/app/worker"
	"github.com/adverax/codeatlas/internal/platform/config"
	"github.com/adverax/codeatlas/internal/platform/log"
	"github.com/adverax/codeatlas/internal/platform/migrate"
	"github.com/adverax/codeatlas/internal/platform/postgres"
)

func main() {
	if err := run(os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "codeatlas: "+err.Error())
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("missing subcommand\n%s", usage)
	}

	// Help and unknown-command handling must not require configuration.
	switch args[1] {
	case "-h", "--help", "help":
		fmt.Println(usage)
		return nil
	case "serve", "worker", "migrate":
		// handled below, after config load
	default:
		return fmt.Errorf("unknown subcommand %q\n%s", args[1], usage)
	}

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	logger := log.New(cfg.LogLevel)

	// Signal-aware context: SIGINT/SIGTERM cancels ctx, cascading graceful
	// shutdown through server, worker, and relay (forge:engineering-standards §3).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch args[1] {
	case "serve":
		return server.Run(ctx, cfg, logger)
	case "worker":
		return worker.Run(ctx, cfg, logger)
	case "migrate":
		return runMigrate(ctx, cfg, logger, args[2:])
	default:
		return fmt.Errorf("unknown subcommand %q\n%s", args[1], usage)
	}
}

func runMigrate(ctx context.Context, cfg config.Config, logger *slog.Logger, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("migrate: missing direction (up|down)")
	}
	pool, err := postgres.Connect(ctx, cfg.DB)
	if err != nil {
		return err
	}
	defer pool.Close()

	switch args[0] {
	case "up":
		return migrate.Up(ctx, pool, logger)
	case "down":
		return migrate.Down(ctx, pool, logger)
	default:
		return fmt.Errorf("migrate: unknown direction %q (want up|down)", args[0])
	}
}

const usage = `usage: codeatlas <command> [args]

commands:
  serve          run the HTTP API server
  worker         run the background job runner (outbox relay)
  migrate up     apply database migrations
  migrate down   revert the last database migration`
