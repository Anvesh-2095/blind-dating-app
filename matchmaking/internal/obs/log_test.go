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
