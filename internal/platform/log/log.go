// Package log builds the structured (slog) logger used across codeatlas
// (forge:engineering-standards §5).
package log

import (
	"log/slog"
	"os"
	"strings"
)

// New returns a JSON slog.Logger at the given level (debug|info|warn|error,
// defaulting to info for an unknown value).
func New(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
