package engine

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/events"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/scoring"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/spatial"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// idleBackoff is how long to wait after finding no due hex.
//
// Short, because a hex becoming due is the common case and this is the only
// thing standing between an idle worker and a hot spin on Redis.
const idleBackoff = 250 * time.Millisecond

// Worker leases one hex at a time and matches the users in it.
//
// Workers are interchangeable by design: work is leased rather than assigned,
// so a dead worker's hex simply becomes due again and another picks it up. That
// is what rules out region pinning, which would create hot spots (one worker
// owns Mumbai, another a village) and a manual rebalancing problem on every
// deploy (04 §5 step 1).
type Worker struct {
	id      string
	store   *store.Store
	indexer *spatial.Indexer
	events  events.Producer
	weights scoring.Weights
	cfg     *config.Config
	log     *slog.Logger
}

// NewWorker builds a worker. id must be unique per worker for claim
// attribution — hostname plus index is enough.
func NewWorker(
	id string,
	st *store.Store,
	ix *spatial.Indexer,
	ev events.Producer,
	weights scoring.Weights,
	cfg *config.Config,
	log *slog.Logger,
) *Worker {
	return &Worker{
		id:      id,
		store:   st,
		indexer: ix,
		events:  ev,
		weights: weights,
		cfg:     cfg,
		log:     log.With("worker_id", id),
	}
}

// Run processes hexes until ctx is cancelled.
//
// No drain window and no in-flight protection needed: cancelling mid-tick is
// safe because the lease simply expires and another worker picks the hex up.
// Nothing is lost, which is the same property that makes a dead worker a
// non-event.
func (w *Worker) Run(ctx context.Context) {
	w.log.Info("engine worker started", "tick", w.cfg.BatchTick)

	for {
		if ctx.Err() != nil {
			w.log.Info("engine worker stopping", "reason", ctx.Err())
			return
		}

		err := w.tick(ctx)
		switch {
		case err == nil:
			// Processed a hex. Loop straight back round — there may be more
			// due right now, and sleeping would add latency for no reason.

		case errors.Is(err, store.ErrNoWork):
			// Nothing due. Back off briefly rather than spinning on Redis.
			select {
			case <-ctx.Done():
				return
			case <-time.After(idleBackoff):
			}

		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			w.log.Info("engine worker stopping", "reason", err)
			return

		default:
			// One bad hex must not kill the worker. The lease expires and the
			// hex comes back round; if the fault is Redis-wide, the backoff
			// below keeps this from becoming a tight error loop.
			w.log.Error("tick failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(idleBackoff):
			}
		}
	}
}

// tick leases one hex and runs the nine-step loop over it (04 §5).
func (w *Worker) tick(ctx context.Context) error {
	// INVARIANT 1: now comes from the Redis clock. Workers drift, and both the
	// lease comparison and every candidate's attempt number are derived from
	// this number.
	now, err := w.store.Now(ctx)
	if err != nil {
		return err
	}

	// Step 1 — lease. One atomic Lua script: find the oldest due hex and push
	// its next-due forward. Between those two as separate commands, a second
	// worker finds the same hex and both process it — a gap of milliseconds,
	// but hit routinely with many workers on a tick.
	hex, err := w.store.LeaseHex(ctx, now, w.cfg.WorkLeaseTTL)
	if err != nil {
		return err
	}

	// Step 9 runs whatever happens below: either the hex is rescheduled for
	// the next tick, or — if its queue is now empty — deregistered. Both
	// inside one Lua script, because that is the empty-queue race.
	defer w.finish(ctx, hex)

	// Steps 2 and 3 — gather the centre and its rings, oldest N per cell.
	centre, ring, err := Gather(ctx, w.store, w.indexer, GatherParams{
		Hex:          hex,
		MaxK:         w.cfg.MaxK,
		AttemptsPerK: w.cfg.AttemptsPerK,
		Tick:         w.cfg.BatchTick,
		Cap:          int64(w.cfg.BatchCapPerSide),
		Now:          now,
	})
	if err != nil {
		return err
	}
	if len(centre) == 0 {
		// Nothing here to claim. Ring users belong to other centres.
		return nil
	}

	// Record that the widest ring was actually searched, BEFORE matching.
	// This is the evidence the exhausted prompt requires, and it must be
	// written even for users who go on to match — the alternative is ordering
	// it after the commit, where a matched user's marker is pointless and an
	// unmatched user's is identical.
	w.markMaxKSeen(ctx, centre, ring)

	// Steps 4, 5 and 6 — filter, score, solve.
	//
	// The floor comes from the OLDEST centre candidate. ZRANGE returned them
	// oldest-first, so centre[0] has waited longest and has earned the most
	// lenient floor. Using anyone else's would hold the most patient user to a
	// stricter bar than their wait has bought them.
	oldest := centre[0]
	attempt := scoring.Attempt(oldest.Payload.JoinedAt, now, w.cfg.BatchTick)
	floor := scoring.FloorFor(attempt, w.cfg.ScoreFloors)

	pairs := scoring.Solve(centre, ring, w.weights, w.cfg.DistancePenalty, floor)

	// Steps 7 and 8 — claim and commit each pair.
	matched := make(map[string]struct{}, len(pairs)*2)
	for _, pair := range pairs {
		err := Commit(ctx, w.store, w.events, w.id, pair, w.cfg, attempt)
		switch {
		case err == nil:
			matched[pair.A.UserID] = struct{}{}
			matched[pair.B.UserID] = struct{}{}
			w.log.Info("matched",
				"hex", hex,
				"user_a", pair.A.UserID,
				"user_b", pair.B.UserID,
				"ring", pair.Ring,
				"raw", pair.RawScore,
				"effective", pair.EffectiveScore,
				"attempt", attempt)

		case errors.Is(err, ErrClaimLost):
			// Another worker got there first. Expected with overlapping rings.

		default:
			// Do not abandon the remaining pairs for one failure.
			w.log.Error("commit failed",
				"user_a", pair.A.UserID, "user_b", pair.B.UserID, "err", err)
		}
	}

	// The prompt fires on an EVENT — this hex's attempts being exhausted — not
	// on a wall clock. Only the engine knows when a user's last attempt
	// actually completed, which is why pooling cannot own this timer.
	w.promptExhausted(ctx, centre, matched, now)

	return nil
}

// markMaxKSeen records every candidate evaluated at the widest ring (04 §5.1).
//
// This closes the one place where deriving the attempt number from the clock
// LIES. Under load a user can cross attempt > max_attempts in wall-clock terms
// without the engine ever having reached k=max — and would then be told "we
// searched everywhere" when only the centre was tried.
//
// Set once, never incremented: the only per-attempt state in the system.
func (w *Worker) markMaxKSeen(ctx context.Context, centre, ring []scoring.Candidate) {
	for _, group := range [][]scoring.Candidate{centre, ring} {
		for _, c := range group {
			if c.K < w.cfg.MaxK {
				// This user has not earned the widest ring yet.
				continue
			}
			if err := w.store.MarkMaxKSeen(ctx, c.Payload.UserID, w.cfg.MaxKSeenTTL); err != nil {
				w.log.Warn("maxk_seen marker failed",
					"user_id", c.Payload.UserID, "err", err)
			}
		}
	}
}

// promptExhausted publishes EXHAUSTED to unmatched centre users who have run
// out of ladder (04 §5.1, §7).
//
// TWO conditions, both required:
//
//	attempt > max_attempts        — they have waited out the whole ladder
//	maxk_seen:{user_id} exists    — and the widest ring was genuinely searched
//
// The second is what stops the lie described on markMaxKSeen.
func (w *Worker) promptExhausted(
	ctx context.Context,
	centre []scoring.Candidate,
	matched map[string]struct{},
	now int64,
) {
	maxAttempts := scoring.MaxAttempts(w.cfg.ScoreFloors)

	for _, c := range centre {
		userID := c.Payload.UserID
		if _, done := matched[userID]; done {
			continue
		}

		attempt := scoring.Attempt(c.Payload.JoinedAt, now, w.cfg.BatchTick)
		if attempt <= maxAttempts {
			continue
		}

		seen, err := w.store.HasMaxKSeen(ctx, userID)
		if err != nil {
			w.log.Warn("maxk_seen check failed", "user_id", userID, "err", err)
			continue
		}
		if !seen {
			// Out of ladder on the clock, but the widest ring was never
			// actually reached. Keep trying rather than lying to them.
			continue
		}

		// SET NX is the idempotency guard. A prompted user STAYS QUEUED while
		// they decide — the engine keeps evaluating them at k=max on the
		// lowest floor, so a match arriving mid-dialog is free upside — which
		// means without this the prompt would re-publish every single tick.
		first, err := w.store.MarkPrompted(ctx, userID, w.cfg.PromptedTTL)
		if err != nil {
			w.log.Warn("prompted marker failed", "user_id", userID, "err", err)
			continue
		}
		if !first {
			continue
		}

		if err := w.store.Notify(ctx, userID, models.Notification{
			Type: models.EventExhausted,
		}); err != nil {
			w.log.Warn("exhausted notify failed", "user_id", userID, "err", err)
		}

		obs.PromptReachedTotal.Inc()
		w.log.Info("search exhausted", "user_id", userID, "attempt", attempt)
	}
}

// finish closes out the hex: reschedule it, or deregister it if empty
// (04 §5 step 9).
//
// Uses its own context. The ctx passed to tick may already be cancelled during
// shutdown, and skipping this would leave the hex leased until its TTL lapses —
// a 30-second gap where nobody processes it.
func (w *Worker) finish(ctx context.Context, hex string) {
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	}

	now, err := w.store.Now(ctx)
	if err != nil {
		w.log.Warn("finish: redis time failed", "hex", hex, "err", err)
		return
	}

	rescheduled, err := w.store.FinishHex(ctx, hex, now+int64(w.cfg.BatchTick.Seconds()))
	if err != nil {
		w.log.Warn("finish hex failed", "hex", hex, "err", err)
		return
	}
	if !rescheduled {
		w.log.Debug("hex deregistered, queue empty", "hex", hex)
	}
}
