// Command pooling is the Spatial Pooling Service.
//
// It owns construction, wiring and lifecycle — and no business logic. Every
// decision lives in internal/pool; this file only assembles the pieces and
// takes them down in the right order.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/auth"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/events"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/pool"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/reaper"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/spatial"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// shutdownTimeout bounds srv.Shutdown after the streams have been released.
// By then nothing should be in flight, so this only fires if something is
// genuinely stuck.
const shutdownTimeout = 10 * time.Second

func main() {
	// os.Exit skips deferred functions, so all the work happens in run() and
	// main does nothing but turn an error into an exit code.
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "pooling: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	// 1. Config first, and FAIL HARD if it is wrong (04 §11.4). A deploy that
	// dies visibly leaves the previous version serving; a service that starts
	// healthy, passes readiness, then errors on every request is far worse.
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	// 2. Logger. Installs itself as the slog default, which is what
	// obs.FromContext falls back to outside a request path.
	log := obs.NewLogger(cfg.LogLevel)

	// The root context stops the background goroutines during shutdown. It is
	// deliberately NOT tied to the signal: held streams must survive the drain
	// window, which runs before this is cancelled.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 3. Redis. Pings at construction so a bad REDIS_ADDR fails the deploy
	// rather than the first user request.
	st, err := store.New(ctx, cfg)
	if err != nil {
		return fmt.Errorf("redis: %w", err)
	}
	defer func() { _ = st.Close() }()

	// 4. Spatial indexer, pinned to one resolution.
	indexer, err := spatial.NewIndexer(cfg.H3Resolution)
	if err != nil {
		return fmt.Errorf("spatial: %w", err)
	}

	// 5. Public key ONLY. This service verifies tokens and must never be able
	// to mint one (04 §4.2).
	pub, err := auth.LoadPublicKey(cfg.JWTPublicKeyPath)
	if err != nil {
		return fmt.Errorf("jwt key: %w", err)
	}

	// 6. Events. No-op for now; swapping in a real Kafka producer is one line.
	producer := events.NewNoop(log)
	defer func() { _ = producer.Close() }()

	// 7. ONE PubSub for the whole instance (invariant 5), fan-out in the
	// background.
	registry := pool.NewRegistry(ctx, st.Raw(), log)
	defer func() { _ = registry.Close() }()
	go registry.Run(ctx)

	// 8. The choreography.
	svc := pool.NewService(st, indexer, registry, producer, cfg, log)

	// 9. HTTP. gin.New rather than gin.Default: Default installs a text-format
	// request logger that would sit alongside our JSON one. Recovery stays —
	// a panic in a handler would otherwise take the instance down and drop
	// every held stream with it.
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	engine.Use(gin.Recovery())

	ready := &pool.Readiness{}
	pool.RegisterRoutes(engine, svc, pub, cfg, ready)

	// 10. Ghost sweep.
	go reaper.New(st, cfg, log).Run(ctx)

	// 11. Serve.
	srv := &http.Server{
		Addr:    ":" + cfg.Port,
		Handler: engine,
		// No WriteTimeout on purpose: SSE streams are held for the length of a
		// search, and a write deadline would cut them off mid-flight.
		ReadHeaderTimeout: 10 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Info("pooling service listening",
			"port", cfg.Port,
			"h3_resolution", cfg.H3Resolution,
			"max_k", cfg.MaxK,
			"batch_tick", cfg.BatchTick)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	// 12. Wait for a signal, or for the server to fall over on its own.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)

	select {
	case err := <-serverErr:
		return fmt.Errorf("listen: %w", err)
	case sig := <-signals:
		log.Info("shutdown signal received", "signal", sig.String())
	}

	drain(srv, ready, cancel, cfg, log, signals)
	return nil
}

// drain stops the service without dequeuing the people using it (04 §2.2).
//
// THE ORDER IS THE POINT. Connection drop is the liveness signal, so closing
// every SSE stream at once looks exactly like every searcher walking away
// simultaneously — a rolling deploy would otherwise silently dequeue the whole
// queue. This is one of the two mechanisms that stop that; the other is that
// /join is idempotent, so a reconnect resumes instead of restarting the ladder.
func drain(
	srv *http.Server,
	ready *pool.Readiness,
	cancel context.CancelFunc,
	cfg *config.Config,
	log *slog.Logger,
	signals <-chan os.Signal,
) {
	// STEP 1 — fail readiness FIRST, before the drain window. The load
	// balancer stops routing new joins here. Doing it after the sleep would
	// keep sending searchers to an instance about to close on them.
	ready.StartDraining()
	log.Info("draining: readiness failing, existing streams held",
		"drain", cfg.ShutdownDrain)

	// STEP 2 — hold existing streams for the drain window. They keep running
	// and can still be matched. Most searches finish within 90s, so the
	// majority complete untouched.
	select {
	case <-time.After(cfg.ShutdownDrain):
		log.Info("drain window elapsed")
	case sig := <-signals:
		// A second signal means an operator wants out now.
		log.Warn("second signal, cutting the drain short", "signal", sig.String())
	}

	// STEP 3 — cancel the root context. Fan-out and reaper stop; held streams
	// return ErrClientGone and unwind.
	cancel()

	// STEP 4 — only now does Shutdown return promptly. Called before step 3 it
	// would block on every long-lived SSE connection until this timeout.
	shutdownCtx, stop := context.WithTimeout(context.Background(), shutdownTimeout)
	defer stop()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("graceful shutdown timed out, forcing close", "err", err)
		_ = srv.Close()
	}

	// STEP 5 — registry and store close via run()'s defers.
	log.Info("pooling service stopped")
}
