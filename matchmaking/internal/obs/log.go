// Package obs owns logging and metrics construction for both binaries.
//
// It deliberately holds no business logic and imports no other internal
// package. Everything here is called by pool, engine, store and the two
// mains; if obs imported any of them the dependency graph would cycle.
package obs

import (
	"context"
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

// loggerKey is the context key under which the request-scoped logger is stored.
//
// It is an unexported struct type, not a string, and that matters. Context keys
// share one global key space across every package in the binary, and retrieval
// compares them with ==. A string key like "logger" collides silently with any
// other package that picked the same string: the second write wins, the reader
// gets the wrong object, and nothing complains at compile time. (go vet flags
// basic-typed context keys for exactly this reason.)
//
// Because loggerKey is unexported, no other package can name the type or build
// a value of it, and two packages that each define their own are distinct types
// that never compare equal. Collision becomes impossible by construction.
//
// struct{} occupies zero bytes — this is a type identity, not a carrier.
type loggerKey struct{}

// WithRequestID returns a context carrying a logger that stamps request_id on
// every line written through it.
//
// Call it once at the top of a request; everything below calls FromContext and
// gets the ID for free. The alternative — threading a requestID string through
// every signature down to the store layer — is the thing this exists to avoid.
//
// It extends whatever logger is already in ctx rather than starting from the
// default, so fields added by an earlier caller survive. slog's With returns a
// NEW logger instead of mutating the receiver, which is what makes this safe
// when several requests run concurrently.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	logger := FromContext(ctx).With("request_id", requestID)
	return context.WithValue(ctx, loggerKey{}, logger)
}

// FromContext returns the request-scoped logger, or the process default when
// ctx carries none.
//
// It never returns nil. Callers are in request paths, where a nil logger would
// panic at the point of use; a default that logs slightly less context is an
// enormously better failure mode. This is the fallback NewLogger's SetDefault
// call exists to make consistent — without it this would return a text handler
// writing to stderr.
func FromContext(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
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
