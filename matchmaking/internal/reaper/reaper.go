// Package reaper removes queue entries whose owner stopped heartbeating.
//
// With asynchronous chat this is a QUALITY problem rather than a correctness
// one (04 §4.10) — a matched-but-absent user now just leaves a message in an
// inbox rather than stranding someone in an empty room. But they still consume
// a match slot, and under one-session-at-a-time a wasted slot locks a real user
// out for up to 72 hours. Hence: keep it.
package reaper

import (
	"context"
	"log/slog"
	"time"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// Reaper sweeps active hexes for members whose hb:{user_id} has expired.
type Reaper struct {
	store    *store.Store
	interval time.Duration
	log      *slog.Logger
}

func New(st *store.Store, cfg *config.Config, log *slog.Logger) *Reaper {
	return &Reaper{
		store:    st,
		interval: cfg.ReaperInterval,
		log:      log,
	}
}

// Run sweeps every interval until ctx is cancelled.
//
// Every pooling instance runs one of these, and they all sweep the same global
// registry. That is deliberate: the work is idempotent, removing an already-
// removed user is a no-op, and the alternative — electing a single sweeper —
// would reintroduce the coordination the whole design avoids. The cost is some
// duplicated reads, which is cheap against the sweep interval.
func (r *Reaper) Run(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	r.log.Info("ghost reaper started", "interval", r.interval)

	for {
		select {
		case <-ctx.Done():
			r.log.Info("ghost reaper stopping", "reason", ctx.Err())
			return
		case <-ticker.C:
			if n := r.sweep(ctx); n > 0 {
				r.log.Info("reaped ghosts", "count", n)
			}
		}
	}
}

// sweep runs one pass and returns how many entries it removed.
//
// Errors are logged and the sweep continues rather than aborting: one
// unreachable hex must not stop the others being cleaned, and the next tick
// will retry anyway.
func (r *Reaper) sweep(ctx context.Context) int {
	hexes, err := r.store.ActiveHexes(ctx)
	if err != nil {
		r.log.Warn("reaper: listing active hexes failed", "err", err)
		return 0
	}

	var reaped int
	for _, hex := range hexes {
		// Stop promptly on shutdown rather than finishing a long sweep.
		if ctx.Err() != nil {
			return reaped
		}
		reaped += r.sweepHex(ctx, hex)
	}
	return reaped
}

func (r *Reaper) sweepHex(ctx context.Context, hex string) int {
	members, err := r.store.QueueMembers(ctx, hex)
	if err != nil {
		r.log.Warn("reaper: listing queue members failed", "hex", hex, "err", err)
		return 0
	}
	if len(members) == 0 {
		// Empty queue. DELIBERATELY NOT deregistered from mm:work here — that
		// is the engine's FinishHex, which does the emptiness check and the
		// ZREM inside ONE Lua script. Doing it from here in two commands would
		// reintroduce the empty-queue race (04 §4.11): a join landing between
		// the check and the removal orphans that user forever.
		return 0
	}

	// One MGET for the whole hex, not one EXISTS per member.
	dead, err := r.store.DeadUsers(ctx, members)
	if err != nil {
		r.log.Warn("reaper: liveness check failed", "hex", hex, "err", err)
		return 0
	}

	var reaped int
	for _, userID := range dead {
		// NOTE what is NOT checked here: whether the user's connection is
		// still open. A live hb with a dropped connection is the RECONNECT
		// WINDOW (invariant 7) — the user has up to heartbeat_ttl to come back
		// and resume their queue position. Only an expired hb means gone, and
		// that is precisely what DeadUsers reports.
		if err := r.store.Dequeue(ctx, userID, hex); err != nil {
			r.log.Warn("reaper: dequeue failed", "user_id", userID, "hex", hex, "err", err)
			continue
		}
		if err := r.store.ClearUserState(ctx, userID); err != nil {
			r.log.Warn("reaper: clear state failed", "user_id", userID, "err", err)
			// The queue entry is already gone, which is the part that mattered.
		}
		reaped++
		r.log.Debug("reaped ghost", "user_id", userID, "hex", hex)
	}
	return reaped
}
