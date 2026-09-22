package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrNotMatched means the user has no recorded match. Not a failure — it is the
// normal answer for anyone still searching.
var ErrNotMatched = errors.New("user has no recorded match")

// --- Join lock (§5) ---

// AcquireJoinLock attempts SET searching:{user} 1 NX EX ttl.
//
// Returns true if the lock was taken (a fresh join), false if it was already
// held. False is NOT an error: per §2.2 it means re-attach — a double tap or a
// reconnect after a dropped stream. The caller streams against the existing
// queue entry rather than enqueueing again.
//
// This is a lock, not a check-then-act. EXISTS-then-SET has a race window
// between the two commands; one command has none.
func (s *Store) AcquireJoinLock(ctx context.Context, userID string, ttl time.Duration) (bool, error) {
	ok, err := s.rdb.SetNX(ctx, SearchingKey(userID), "1", ttl).Result()
	if err != nil {
		return false, fmt.Errorf("acquire join lock %s: %w", userID, err)
	}
	return ok, nil
}

func (s *Store) ReleaseJoinLock(ctx context.Context, userID string) error {
	if err := s.rdb.Del(ctx, SearchingKey(userID)).Err(); err != nil {
		return fmt.Errorf("release join lock %s: %w", userID, err)
	}
	return nil
}

func (s *Store) IsSearching(ctx context.Context, userID string) (bool, error) {
	n, err := s.rdb.Exists(ctx, SearchingKey(userID)).Result()
	if err != nil {
		return false, fmt.Errorf("exists searching %s: %w", userID, err)
	}
	return n > 0, nil
}

// --- Heartbeat (§5) ---

// Heartbeat refreshes hb:{user} with a fresh TTL. Called on join and on every
// POST /pool/heartbeat.
//
// Expiry is what the reaper sweeps on. Note a dropped connection does NOT
// dequeue immediately (§2.2) — letting this lapse naturally gives a
// reconnecting client a window to resume its queue position.
func (s *Store) Heartbeat(ctx context.Context, userID string, ttl time.Duration) error {
	if err := s.rdb.Set(ctx, HeartbeatKey(userID), "1", ttl).Err(); err != nil {
		return fmt.Errorf("heartbeat %s: %w", userID, err)
	}
	return nil
}

func (s *Store) IsAlive(ctx context.Context, userID string) (bool, error) {
	n, err := s.rdb.Exists(ctx, HeartbeatKey(userID)).Result()
	if err != nil {
		return false, fmt.Errorf("exists heartbeat %s: %w", userID, err)
	}
	return n > 0, nil
}

// DeadUsers returns those whose heartbeat has expired, in ONE round trip.
//
// MGET rather than EXISTS per user: a dense hex holds up to batch_cap_per_side
// (500) members, and checking them individually would be 500 round trips per
// hex per sweep. MGET returns a nil entry for every missing key, which is
// exactly the liveness answer.
//
// A user missing from hb is NOT necessarily gone — they may simply be between
// beats — which is why heartbeat_ttl (30s) spans two client intervals (10s).
// The TTL, not this call, is what tolerates a missed beat.
func (s *Store) DeadUsers(ctx context.Context, userIDs []string) ([]string, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}

	keys := make([]string, len(userIDs))
	for i, id := range userIDs {
		keys[i] = HeartbeatKey(id)
	}

	vals, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("mget heartbeats: %w", err)
	}

	// MGET preserves key order and always returns one entry per key, so index
	// alignment with userIDs is safe here.
	dead := make([]string, 0)
	for i, v := range vals {
		if v == nil {
			dead = append(dead, userIDs[i])
		}
	}
	return dead, nil
}

// --- Pair claim (§6 step 7) ---

// Claim attempts an exclusive short-lived hold on a user for pairing.
//
// Single-key, therefore atomic under any Redis topology including Cluster.
// This is the decision that dissolves the geographic-vs-hash-partitioning
// tension (§6): the read need not be atomic, only the claim.
//
// The TTL is deliberately short (10s). If a worker dies mid-commit the claim
// evaporates and the user is pairable again on the next tick.
func (s *Store) Claim(ctx context.Context, userID, workerID string, ttl time.Duration) (bool, error) {
	ok, err := s.rdb.SetNX(ctx, ClaimKey(userID), workerID, ttl).Result()
	if err != nil {
		return false, fmt.Errorf("claim %s: %w", userID, err)
	}
	return ok, nil
}

// ReleaseClaim undoes a claim. Called when the partner's claim fails, so the
// first user is not locked out for the full TTL over a pairing that never
// happened (§6 step 7).
func (s *Store) ReleaseClaim(ctx context.Context, userID string) error {
	if err := s.rdb.Del(ctx, ClaimKey(userID)).Err(); err != nil {
		return fmt.Errorf("release claim %s: %w", userID, err)
	}
	return nil
}

// --- Prompt state (§6.1) ---

// MarkPrompted returns true only for the first caller.
//
// A prompted user stays queued while deciding, so the engine re-evaluates them
// every tick and would otherwise re-publish EXHAUSTED every 15 seconds. SET NX
// makes the first publish win and the rest no-ops.
//
// The same key gates POST /pool/overnight (§4): if it is absent, the prompt
// has not fired and enrollment is premature.
func (s *Store) MarkPrompted(ctx context.Context, userID string, ttl time.Duration) (bool, error) {
	ok, err := s.rdb.SetNX(ctx, PromptedKey(userID), "1", ttl).Result()
	if err != nil {
		return false, fmt.Errorf("mark prompted %s: %w", userID, err)
	}
	return ok, nil
}

func (s *Store) IsPrompted(ctx context.Context, userID string) (bool, error) {
	n, err := s.rdb.Exists(ctx, PromptedKey(userID)).Result()
	if err != nil {
		return false, fmt.Errorf("exists prompted %s: %w", userID, err)
	}
	return n > 0, nil
}

// --- Max-k evidence (§6.1) ---

// MarkMaxKSeen records that a user was actually evaluated at k = max_k.
//
// This closes the one place where deriving the attempt number from the clock
// lies: under load a user can cross attempt > max_attempts in wall-clock terms
// without the engine ever having reached the widest ring. Without this flag
// they would be told "we searched everywhere" when one ring was tried.
//
// Set once, never incremented — the only per-attempt state in the system.
func (s *Store) MarkMaxKSeen(ctx context.Context, userID string, ttl time.Duration) error {
	if err := s.rdb.Set(ctx, MaxKSeenKey(userID), "1", ttl).Err(); err != nil {
		return fmt.Errorf("mark maxk seen %s: %w", userID, err)
	}
	return nil
}

func (s *Store) HasMaxKSeen(ctx context.Context, userID string) (bool, error) {
	n, err := s.rdb.Exists(ctx, MaxKSeenKey(userID)).Result()
	if err != nil {
		return false, fmt.Errorf("exists maxk seen %s: %w", userID, err)
	}
	return n > 0, nil
}

// --- Delivery marker (§6.3) ---

// MarkDelivered records that a match reached the user over SSE, so the
// Notification Service can skip a redundant push.
//
// Best-effort like everything else in Redis (§3.1): losing it costs a
// duplicate notification, which is cosmetic rather than incorrect.
func (s *Store) MarkDelivered(ctx context.Context, sessionID string, ttl time.Duration) error {
	if err := s.rdb.Set(ctx, DeliveredKey(sessionID), "1", ttl).Err(); err != nil {
		return fmt.Errorf("mark delivered %s: %w", sessionID, err)
	}
	return nil
}

// --- Match result (§6.1, polling fallback) ---

// MarkMatched records which session a user was paired into.
//
// Called by the engine at commit, immediately before ClearUserState wipes the
// queue entry. This key is what lets GET /pool/status answer "matched" at all —
// see MatchedKey for why the polling fallback is otherwise broken.
//
// Best-effort like everything else in Redis (§3.1): losing it costs a polling
// client the session id, and they recover through the Kafka-backed session
// record instead.
func (s *Store) MarkMatched(ctx context.Context, userID, sessionID string, ttl time.Duration) error {
	if err := s.rdb.Set(ctx, MatchedKey(userID), sessionID, ttl).Err(); err != nil {
		return fmt.Errorf("mark matched %s: %w", userID, err)
	}
	return nil
}

// MatchedSession returns the session a user was paired into.
// Returns ErrNotMatched when there is none — not an error condition.
func (s *Store) MatchedSession(ctx context.Context, userID string) (string, error) {
	sessionID, err := s.rdb.Get(ctx, MatchedKey(userID)).Result()
	if errors.Is(err, redis.Nil) {
		return "", ErrNotMatched
	}
	if err != nil {
		return "", fmt.Errorf("read matched %s: %w", userID, err)
	}
	return sessionID, nil
}

// --- Bulk cleanup ---

// ClearUserState removes every per-user marker in one round trip.
// Used by the engine's commit step (§6 step 8) and on explicit leave.
//
// DEL is variadic and idempotent — absent keys are simply counted as zero.
func (s *Store) ClearUserState(ctx context.Context, userID string) error {
	err := s.rdb.Del(ctx,
		SearchingKey(userID),
		HeartbeatKey(userID),
		PromptedKey(userID),
		MaxKSeenKey(userID),
		PayloadKey(userID),
	).Err()
	if err != nil {
		return fmt.Errorf("clear state %s: %w", userID, err)
	}
	return nil
}
