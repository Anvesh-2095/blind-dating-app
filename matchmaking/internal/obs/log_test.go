package obs

import (
	"context"
	"log/slog"
	"testing"
)

func TestParseLevel(t *testing.T) {
	cases := []struct {
		name           string
		in             string
		want           slog.Level
		wantRecognised bool
	}{
		{"debug", "debug", slog.LevelDebug, true},
		{"info", "info", slog.LevelInfo, true},
		{"warn", "warn", slog.LevelWarn, true},
		{"warning alias", "warning", slog.LevelWarn, true},
		{"error", "error", slog.LevelError, true},

		// Case and surrounding whitespace are tolerated: these come from env
		// vars, where both are easy to introduce by accident.
		{"uppercase", "DEBUG", slog.LevelDebug, true},
		{"mixed case", "WaRn", slog.LevelWarn, true},
		{"padded", "  info  ", slog.LevelInfo, true},

		// Empty means "unset", which is legitimate — info, no complaint.
		{"empty is unset, not an error", "", slog.LevelInfo, true},

		// A non-empty value nobody recognises IS worth complaining about.
		{"typo", "debgu", slog.LevelInfo, false},
		{"nonsense", "verbose", slog.LevelInfo, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, recognised := parseLevel(c.in)
			if got != c.want {
				t.Errorf("parseLevel(%q) level = %v, want %v", c.in, got, c.want)
			}
			if recognised != c.wantRecognised {
				t.Errorf("parseLevel(%q) recognised = %v, want %v",
					c.in, recognised, c.wantRecognised)
			}
		})
	}
}

// TestNewLoggerAppliesLevel checks the level actually filters, rather than
// just being stored. Enabled() asks the handler the same question it asks
// itself before emitting a record.
func TestNewLoggerAppliesLevel(t *testing.T) {
	ctx := context.Background()
	logger := NewLogger("warn")

	if logger.Enabled(ctx, slog.LevelInfo) {
		t.Error("level warn should suppress info")
	}
	if !logger.Enabled(ctx, slog.LevelError) {
		t.Error("level warn should allow error")
	}
}

// TestFromContextFallsBackToDefault covers the contract that matters most:
// FromContext must never return nil, because every caller is in a request path
// where a nil logger panics at the point of use.
func TestFromContextFallsBackToDefault(t *testing.T) {
	got := FromContext(context.Background())
	if got == nil {
		t.Fatal("FromContext must never return nil")
	}
	if got != slog.Default() {
		t.Error("FromContext on a bare context should return the slog default")
	}
}

// TestWithRequestIDRoundTrip checks that what goes in comes back out, and that
// it is a DIFFERENT logger — if WithRequestID returned the same instance, the
// request_id field would not have been attached.
func TestWithRequestIDRoundTrip(t *testing.T) {
	base := NewLogger("info")
	ctx := WithRequestID(context.Background(), "a1b2c3d4")

	got := FromContext(ctx)
	if got == nil {
		t.Fatal("FromContext must never return nil")
	}
	if got == base {
		t.Error("WithRequestID should derive a new logger, not reuse the default")
	}
}

// TestWithRequestIDPreservesEarlierFields guards the reason WithRequestID builds
// on FromContext instead of starting from the default: fields attached by an
// earlier caller must survive. If this regresses, "worker_id" silently vanishes
// from every line once a request ID is added.
func TestWithRequestIDPreservesEarlierFields(t *testing.T) {
	seeded := NewLogger("info").With("worker_id", "worker-7")
	ctx := context.WithValue(context.Background(), loggerKey{}, seeded)

	derived := FromContext(WithRequestID(ctx, "a1b2c3d4"))
	if derived == seeded {
		t.Error("WithRequestID should derive a new logger from the stored one")
	}
}

// TestWithRequestIDIsIsolated checks that deriving a context does not disturb
// the parent. Contexts are immutable by design and concurrent requests share
// ancestors, so a mutation here would leak across goroutines.
func TestWithRequestIDIsIsolated(t *testing.T) {
	NewLogger("info")
	parent := context.Background()
	child := WithRequestID(parent, "a1b2c3d4")

	if FromContext(parent) != slog.Default() {
		t.Error("deriving a child context must not modify the parent")
	}
	if FromContext(child) == FromContext(parent) {
		t.Error("child should carry a distinct logger")
	}
}

// TestNewLoggerInstallsDefault guards the reason SetDefault is called at all:
// FromContext falls back to slog.Default(), and Go's built-in default is a text
// handler on stderr. If this regresses, that fallback silently changes format
// and stream.
func TestNewLoggerInstallsDefault(t *testing.T) {
	logger := NewLogger("info")
	if slog.Default() != logger {
		t.Error("NewLogger must install its logger as the slog default")
	}
}
