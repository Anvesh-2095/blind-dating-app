package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/pool"
)

// The drain sequence is the most consequential code in this binary and cannot
// be exercised end-to-end on Windows, which has no deliverable SIGTERM. These
// tests drive drain() directly so the ordering is verified on every platform.

func testLogger() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

// TestDrainFailsReadinessBeforeWaiting is THE ordering assertion.
//
// Readiness must flip FIRST so the load balancer stops routing new joins, and
// only then does the drain window begin. Reversed, new searchers keep landing
// on an instance that is about to close their connection.
func TestDrainFailsReadinessBeforeWaiting(t *testing.T) {
	ready := &pool.Readiness{}
	cfg := &config.Config{ShutdownDrain: 500 * time.Millisecond}
	srv := &http.Server{}
	_, cancel := context.WithCancel(context.Background())

	if ready.IsDraining() {
		t.Fatal("readiness should start healthy")
	}

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		drain(srv, ready, cancel, cfg, testLogger(), make(chan os.Signal))
	}()

	// Well inside the drain window: readiness must ALREADY be failing.
	time.Sleep(100 * time.Millisecond)
	if !ready.IsDraining() {
		t.Error("readiness must fail before the drain window, not after it")
	}

	select {
	case <-drained:
	case <-time.After(3 * time.Second):
		t.Fatal("drain never completed")
	}
}

// TestDrainHoldsForTheFullWindow — held streams keep running and can still be
// matched during the window (04 §2.2). Cutting it short would drop searches
// that were about to succeed.
func TestDrainHoldsForTheFullWindow(t *testing.T) {
	ready := &pool.Readiness{}
	cfg := &config.Config{ShutdownDrain: 400 * time.Millisecond}
	srv := &http.Server{}
	_, cancel := context.WithCancel(context.Background())

	start := time.Now()
	drain(srv, ready, cancel, cfg, testLogger(), make(chan os.Signal))
	elapsed := time.Since(start)

	if elapsed < cfg.ShutdownDrain {
		t.Errorf("drain took %v, must hold streams for at least %v", elapsed, cfg.ShutdownDrain)
	}
}

// TestDrainCancelsRootContext — the fan-out loop and the reaper stop here, and
// held streams unwind. Without it srv.Shutdown would block on every long-lived
// SSE connection until its own timeout.
func TestDrainCancelsRootContext(t *testing.T) {
	ready := &pool.Readiness{}
	cfg := &config.Config{ShutdownDrain: 50 * time.Millisecond}
	srv := &http.Server{}
	ctx, cancel := context.WithCancel(context.Background())

	drain(srv, ready, cancel, cfg, testLogger(), make(chan os.Signal))

	select {
	case <-ctx.Done():
	default:
		t.Error("drain must cancel the root context so background goroutines stop")
	}
}

// TestDrainSecondSignalCutsItShort — an operator sending SIGTERM twice wants
// out now, not in another 60 seconds.
func TestDrainSecondSignalCutsItShort(t *testing.T) {
	ready := &pool.Readiness{}
	cfg := &config.Config{ShutdownDrain: 30 * time.Second} // would hang the test
	srv := &http.Server{}
	_, cancel := context.WithCancel(context.Background())

	signals := make(chan os.Signal, 1)

	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		drain(srv, ready, cancel, cfg, testLogger(), signals)
		done <- time.Since(start)
	}()

	time.Sleep(50 * time.Millisecond)
	signals <- syscall.SIGTERM

	select {
	case elapsed := <-done:
		if elapsed > 5*time.Second {
			t.Errorf("second signal took %v to take effect; it should be immediate", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a second signal did not cut the drain short")
	}
}
