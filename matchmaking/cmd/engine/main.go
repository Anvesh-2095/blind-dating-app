// Command engine is the Matching Engine.
//
// Construction, wiring and lifecycle only — every decision lives in
// internal/engine and internal/scoring.
//
// Unlike cmd/pooling there is NO DRAIN WINDOW. The engine holds no client
// connections, and cancelling a worker mid-tick is safe: the hex's lease simply
// expires and another worker picks it up. That is the same property that makes
// a crashed worker a non-event (04 §5 step 1).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/engine"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/events"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/scoring"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/spatial"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// workerStopTimeout bounds how long to wait for workers to finish their
// current tick. A tick is normally milliseconds; this only fires if one is
// genuinely stuck on Redis.
const workerStopTimeout = 15 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "engine: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	log := obs.NewLogger(cfg.LogLevel)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.New(ctx, cfg)
	if err != nil {
		return fmt.Errorf("redis: %w", err)
	}
	defer func() { _ = st.Close() }()

	indexer, err := spatial.NewIndexer(cfg.H3Resolution)
	if err != nil {
		return fmt.Errorf("spatial: %w", err)
	}

	// Parsed here rather than in config so config stays dependency-free. A bad
	// CATEGORY_WEIGHTS fails the boot visibly — which is the point, because
	// this string is the only place a mistyped category name can enter the
	// system, and a silently dropped category just degrades match quality.
	weights, err := scoring.ParseWeights(cfg.CategoryWeights)
	if err != nil {
		return fmt.Errorf("category weights: %w", err)
	}

	producer := events.NewNoop(log)
	defer func() { _ = producer.Close() }()

	// The engine serves no API. /metrics and /healthz exist only so Prometheus
	// can scrape it and the orchestrator can tell whether the process is up.
	metricsSrv := startMetricsServer(cfg, log)

	workers := spawnWorkers(ctx, cfg, st, indexer, producer, weights, log)

	// Wait for a signal, then stop.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	sig := <-signals
	log.Info("shutdown signal received", "signal", sig.String())

	stop(cancel, workers, metricsSrv, log)
	return nil
}

// spawnWorkers starts cfg.EngineWorkers goroutines and returns a WaitGroup
// that completes when all of them have stopped.
//
// Worker count defaults to NumCPU because the work is CPU-bound vector maths —
// more workers than cores only adds scheduling overhead. They scale by hex,
// not by region: any worker handles any hex, which is what rules out the hot
// spots and manual rebalancing that region pinning would create.
func spawnWorkers(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	indexer *spatial.Indexer,
	producer events.Producer,
	weights scoring.Weights,
	log *slog.Logger,
) *sync.WaitGroup {
	// Hostname prefixes the worker id so claim:{user} values identify which
	// POD held a claim, not just which goroutine — useful when two instances
	// are contending.
	host, err := os.Hostname()
	if err != nil {
		host = "unknown-host"
	}

	var wg sync.WaitGroup
	for i := 0; i < cfg.EngineWorkers; i++ {
		id := fmt.Sprintf("%s-%d", host, i)
		w := engine.NewWorker(id, st, indexer, producer, weights, cfg, log)

		wg.Add(1)
		go func() {
			defer wg.Done()
			w.Run(ctx)
		}()
	}

	log.Info("engine started",
		"workers", cfg.EngineWorkers,
		"host", host,
		"tick", cfg.BatchTick,
		"max_k", cfg.MaxK,
		"floors", cfg.ScoreFloors)

	return &wg
}

// startMetricsServer exposes /metrics and /healthz.
//
// A listen failure is logged rather than fatal: losing observability should not
// stop the engine matching people.
func startMetricsServer(cfg *config.Config, log *slog.Logger) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", obs.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("metrics server stopped", "err", err)
		}
	}()
	return srv
}

// stop cancels the workers and waits for them, with a timeout.
//
// No drain window: a worker cancelled mid-tick leaves its hex leased, and that
// lease expires on its own work_lease_ttl so another instance picks the hex up.
// Nothing is lost, which is why this is far simpler than pooling's shutdown.
func stop(
	cancel context.CancelFunc,
	workers *sync.WaitGroup,
	metricsSrv *http.Server,
	log *slog.Logger,
) {
	cancel()

	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()

	select {
	case <-done:
		log.Info("all workers stopped")
	case <-time.After(workerStopTimeout):
		// Safe to abandon: the leases expire regardless, so a stuck worker
		// delays nothing beyond its own hex.
		log.Warn("workers did not stop in time, exiting anyway",
			"timeout", workerStopTimeout)
	}

	shutdownCtx, release := context.WithTimeout(context.Background(), 5*time.Second)
	defer release()
	if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
		_ = metricsSrv.Close()
	}

	log.Info("engine stopped")
}
