// Package obs owns logging and metrics construction for both binaries.
//
// It deliberately holds no business logic and imports no other internal
// package. Everything here is called by pool, engine, store and the two
// mains; if obs imported any of them the dependency graph would cycle.
package obs

import (
	"log/slog"
	"os"
	"strings"
)

// NewLogger builds the process-wide logger: JSON to stdout, filtered at level.
//
// JSON rather than human-readable text because request_id then becomes a field
// you can filter on rather than a substring you grep for — which is what makes
// a single search traceable across pooling, the engine and the session.
//
// stdout rather than a file because a container's runtime collects stdout; logs
// written to a file inside the container die with it.
//
// It also installs the result as the slog default. FromContext falls back to
// slog.Default() when a context carries no logger, and Go's built-in default is
// a TEXT handler on STDERR — so without this, that fallback path would quietly
// emit a different format to a different stream than every other line.
//
// An unrecognised non-empty level falls back to info and warns about it. The
// signature returns no error, so the alternative is silently ignoring a typo in
// LOG_LEVEL and wondering later why debug output never appeared.
func NewLogger(level string) *slog.Logger {
	lvl, recognised := parseLevel(level)

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: lvl,
	}))
	slog.SetDefault(logger)

	if !recognised {
		logger.Warn("unrecognised log level, defaulting to info",
			"requested", level,
			"valid", "debug, info, warn, error")
	}
	return logger
}

// parseLevel maps a config string to a slog.Level.
//
// The bool reports whether the input was understood, NOT whether it was empty.
// Empty means "unset", which is legitimate and maps to info without complaint;
// only a non-empty value nobody recognises is worth warning about.
func parseLevel(level string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug, true
	case "", "info":
		return slog.LevelInfo, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return slog.LevelInfo, false
	}
}
