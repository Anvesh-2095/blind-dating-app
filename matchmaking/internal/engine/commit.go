package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/events"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/scoring"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// ErrClaimLost means another worker got one of the pair first.
//
// Entirely expected, not a failure: overlapping rings mean two workers can
// evaluate the same cross-hex pair in the same tick, and the atomic claim is
// what decides between them. The caller skips the pair and moves on.
var ErrClaimLost = errors.New("claim lost to another worker")

// Commit turns a proposed pair into a session (04 §5 steps 7 and 8).
//
// Returns ErrClaimLost when the pair should simply be skipped.
func Commit(
	ctx context.Context,
	st *store.Store,
	ev events.Producer,
	workerID string,
	pair scoring.Pair,
	cfg *config.Config,
	attempt int,
) error {
	a, b := pair.A, pair.B

	// --- Claim, atomically, one key at a time ---
	//
	// Single-key SET NX is atomic under ANY Redis topology, including Cluster.
	// That is the decision that dissolves the geographic-versus-hash
	// partitioning tension entirely: the READ need not be atomic, only the
	// claim (04 §5 step 7).
	gotA, err := st.Claim(ctx, a.UserID, workerID, cfg.ClaimTTL)
	if err != nil {
		return fmt.Errorf("claim %s: %w", a.UserID, err)
	}
	if !gotA {
		obs.ClaimContentionTotal.Inc()
		return ErrClaimLost
	}

	gotB, err := st.Claim(ctx, b.UserID, workerID, cfg.ClaimTTL)
	if err != nil {
		// Release A on the way out for the same reason as the !gotB branch.
		releaseClaim(ctx, st, a.UserID)
		return fmt.Errorf("claim %s: %w", b.UserID, err)
	}
	if !gotB {
		// RELEASING A MATTERS. Leaving it held would lock A out for the full
		// claim TTL over a pairing that never happened — and A was available,
		// so they could have been matched with someone else this very tick.
		releaseClaim(ctx, st, a.UserID)
		obs.ClaimContentionTotal.Inc()
		return ErrClaimLost
	}

	sessionID := uuid.NewString()

	// --- Record the match BEFORE clearing state ---
	//
	// matched:{user_id} is the only thing that survives this commit, and it is
	// what lets GET /pool/status answer "matched" with a session id after the
	// queue entry is gone. Written after the clear, there would be a window
	// where a polling client sees not_found for a match that already formed —
	// precisely the case 04 §5.1 promises is recoverable (TASKS.md item 1b).
	//
	// Best-effort: losing it costs a polling client the session id, and they
	// still recover through the Kafka-backed session record.
	for _, userID := range []string{a.UserID, b.UserID} {
		if err := st.MarkMatched(ctx, userID, sessionID, cfg.MatchedTTL); err != nil {
			// Not fatal. The pair IS matched; this only degrades the polling
			// fallback for that user.
			obs.FromContext(ctx).Warn("match marker failed",
				"user_id", userID, "session_id", sessionID, "err", err)
		}
	}

	// --- Remove both from the live path ---
	if err := st.Dequeue(ctx, a.UserID, a.Hex); err != nil {
		return fmt.Errorf("dequeue %s: %w", a.UserID, err)
	}
	if err := st.Dequeue(ctx, b.UserID, b.Hex); err != nil {
		return fmt.Errorf("dequeue %s: %w", b.UserID, err)
	}

	// Clears searching, hb, prompted, maxk_seen and payload — but NOT
	// matched:{user_id}, deliberately.
	for _, userID := range []string{a.UserID, b.UserID} {
		if err := st.ClearUserState(ctx, userID); err != nil {
			return fmt.Errorf("clear state %s: %w", userID, err)
		}
	}

	// --- Announce ---
	//
	// Kafka first: it is the DURABLE record. One topic, several consumer
	// groups — chat opens the session, notification pushes to absent users,
	// user-core evicts the overnight row. The engine must not know who its
	// consumers are (04 §5.2).
	now, err := st.Now(ctx)
	if err != nil {
		return fmt.Errorf("redis time: %w", err)
	}

	created := events.SessionCreated{
		SessionID:      sessionID,
		UserA:          a.UserID,
		UserB:          b.UserID,
		HexA:           a.Hex,
		HexB:           b.Hex,
		Ring:           pair.Ring,
		RawScore:       pair.RawScore,
		EffectiveScore: pair.EffectiveScore,
		Attempt:        attempt,
		CreatedAt:      now,
		RequestIDA:     a.RequestID,
		RequestIDB:     b.RequestID,
	}
	if err := ev.Publish(ctx, events.TopicSessionCreated, sessionID, created); err != nil {
		// The users are already dequeued and marked. Failing here would leave
		// them matched in Redis with no session downstream, so this error must
		// reach the worker's log loudly.
		return fmt.Errorf("publish session-created %s: %w", sessionID, err)
	}

	// Then the low-latency nudge. Fire and forget by design; Kafka above is
	// the record, so a drop costs latency and nothing else.
	for _, userID := range []string{a.UserID, b.UserID} {
		notification := models.Notification{
			Type:      models.EventMatch,
			SessionID: sessionID,
		}
		if err := st.Notify(ctx, userID, notification); err != nil {
			obs.FromContext(ctx).Warn("notify failed, client will fall back to polling",
				"user_id", userID, "session_id", sessionID, "err", err)
		}
	}

	// CLAIMS ARE NOT DELETED ON SUCCESS. They expire on their own 10s TTL.
	// Deleting one could release a claim another worker has since taken on a
	// user whose state we have already torn down.

	recordMatch(pair, attempt, a, b, now)
	return nil
}

// releaseClaim undoes a claim, logging rather than failing — the caller is
// already on an error path and the claim expires on its own regardless.
func releaseClaim(ctx context.Context, st *store.Store, userID string) {
	if err := st.ReleaseClaim(ctx, userID); err != nil {
		obs.FromContext(ctx).Warn("release claim failed",
			"user_id", userID, "err", err)
	}
}

// recordMatch emits the metrics that 04 §12 exists for.
//
// Raw AND effective, split by ring, is the pair that tunes the distance
// penalty: if k=1 and k=2 matches almost never form it is too steep, and if
// they form as often as k=0 it is too shallow. Neither is answerable from one
// of them alone.
func recordMatch(pair scoring.Pair, attempt int, a, b *models.QueuePayload, now int64) {
	ring := fmt.Sprint(pair.Ring)

	obs.MatchesTotal.WithLabelValues(ring, fmt.Sprint(attempt)).Inc()
	obs.ScoreRaw.WithLabelValues(ring).Observe(pair.RawScore)
	obs.ScoreEffective.WithLabelValues(ring).Observe(pair.EffectiveScore)

	// Wait-to-match per user, not per pair: the two halves of a pair have
	// usually waited very different amounts, and the bucket edges line up with
	// the ladder ticks so this reads as "which attempt did they match on".
	for _, p := range []*models.QueuePayload{a, b} {
		if waited := now - p.JoinedAt; waited >= 0 {
			obs.WaitToMatch.Observe(float64(waited))
		}
	}
}
