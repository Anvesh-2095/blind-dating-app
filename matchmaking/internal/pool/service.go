package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/events"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/spatial"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// Sentinel errors. The handler maps these to status codes; the service never
// names one, so the choreography stays independent of HTTP.
var (
	// ErrBadCoords — latitude outside ±90 or longitude outside ±180. Distinct
	// from a malformed body on purpose (04 §4.5): a bad body is a client bug,
	// bad coordinates are a data bug, and the logs should tell them apart.
	ErrBadCoords = errors.New("coordinates out of range")

	// ErrInconsistentState — the join lock is held but no matching queue entry
	// exists. This is the ONLY case that deserves a 409: a failed SET NX on its
	// own means re-attach, not conflict (invariant 8).
	ErrInconsistentState = errors.New("join lock held but no queue entry")

	// ErrNotPrompted — /overnight before the engine has given up. Enrolling now
	// would skip the live search entirely (04 §4.1).
	ErrNotPrompted = errors.New("exhausted prompt has not fired")

	// ErrNotQueued — no queue entry for this user.
	ErrNotQueued = errors.New("user is not queued")
)

// Status values for models.StatusResponse.
const (
	StateSearching = "searching"
	StateMatched   = "matched"
	StateNotFound  = "not_found"
)

// Service owns the join/leave choreography.
//
// It knows nothing about HTTP status codes, Gin, or SSE framing — the handler
// (T7) owns those. It composes store, spatial, registry and events.
type Service struct {
	store    *store.Store
	indexer  *spatial.Indexer
	registry *Registry
	events   events.Producer
	cfg      *config.Config
	log      *slog.Logger
}

func NewService(
	st *store.Store,
	ix *spatial.Indexer,
	reg *Registry,
	ev events.Producer,
	cfg *config.Config,
	log *slog.Logger,
) *Service {
	return &Service{store: st, indexer: ix, registry: reg, events: ev, cfg: cfg, log: log}
}

// JoinResult is what the handler needs to open the stream.
type JoinResult struct {
	Hex           string
	JoinedAt      int64
	Reattached    bool
	Notifications <-chan models.Notification
}

// Join enqueues the user and returns their notification stream (04 §4.4).
//
// A failed join lock is NOT an error. It means the user is already queued — a
// double tap, or a reconnect after a dropped stream — and the correct response
// is to re-attach against the existing entry (invariant 8). Returning 409 there
// would reset queue position and restart the attempt ladder on every reconnect.
func (s *Service) Join(ctx context.Context, userID string, req *models.JoinRequest) (*JoinResult, error) {
	// Step 1 — validate coordinates before touching Redis.
	if err := spatial.ValidateCoords(req.Latitude, req.Longitude); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadCoords, err)
	}

	// Step 2 — the join lock IS the double-add guard. SET NX is one atomic
	// operation; EXISTS-then-SET has a race window between the two commands.
	fresh, err := s.store.AcquireJoinLock(ctx, userID, s.cfg.JoinLockTTL)
	if err != nil {
		return nil, fmt.Errorf("acquire join lock %s: %w", userID, err)
	}
	if !fresh {
		return s.reattach(ctx, userID)
	}

	result, err := s.freshJoin(ctx, userID, req)
	if err != nil {
		// A transient failure must not lock the user out for join_lock_ttl
		// (15 minutes). Roll back everything this call created.
		s.rollbackJoin(ctx, userID, result)
		return nil, err
	}
	return result, nil
}

// freshJoin runs steps 3-8 for a user who was not already queued.
func (s *Service) freshJoin(ctx context.Context, userID string, req *models.JoinRequest) (*JoinResult, error) {
	// Step 3 — server derives the cell. A client-supplied hex would be
	// spoofable: curl a Manhattan cell and match globally (04 §3.6).
	hex, err := s.indexer.CellFor(req.Latitude, req.Longitude)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadCoords, err)
	}

	// Step 4 — INVARIANT 1. The score comes from the Redis server clock, never
	// time.Now(). Pooling instances drift by seconds even under NTP, and two
	// things break silently otherwise: ZRANGE 0 N stops meaning "oldest first",
	// and the attempt ladder is derived from this number.
	joinedAt, err := s.store.Now(ctx)
	if err != nil {
		return nil, fmt.Errorf("redis time: %w", err)
	}

	// Step 5 — payload beside the queue entry, not as the member (04 §3.4).
	payload := req.ToPayload(userID, hex, joinedAt)
	if err := s.store.Enqueue(ctx, payload, s.cfg.PayloadTTL); err != nil {
		return nil, fmt.Errorf("enqueue %s: %w", userID, err)
	}

	// Step 6 — INVARIANT 17. ZADD NX: a hex already registered has a due time
	// the ENGINE set, and a fresh joiner must not push it back. Without NX a
	// busy hex has its poll time reset by every new joiner, so the most popular
	// areas would be the ones that never get processed.
	if err := s.store.RegisterHex(ctx, hex, joinedAt); err != nil {
		return nil, fmt.Errorf("register hex %s: %w", hex, err)
	}

	// Step 7 — liveness. The reaper sweeps on this expiring.
	if err := s.store.Heartbeat(ctx, userID, s.cfg.HeartbeatTTL); err != nil {
		return nil, fmt.Errorf("heartbeat %s: %w", userID, err)
	}

	// Step 8 — subscribe BEFORE returning. 04 §4.1 folds enqueue and stream
	// into one request precisely so no window exists where the user is queued
	// but nothing is listening; a match landing in that gap would publish to
	// zero subscribers and be lost.
	ch, err := s.registry.Add(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("register notification channel %s: %w", userID, err)
	}

	s.log.Info("joined queue", "user_id", userID, "hex", hex, "joined_at", joinedAt)

	return &JoinResult{Hex: hex, JoinedAt: joinedAt, Notifications: ch}, nil
}

// reattach streams against an existing queue entry.
//
// DOES NOT call Now() and DOES NOT ZADD. Re-stamping the score would reset the
// user's queue position and restart the attempt ladder, which is exactly what
// makes a reconnect harmless instead of punishing (invariants 8 and 9).
func (s *Service) reattach(ctx context.Context, userID string) (*JoinResult, error) {
	payload, err := s.store.GetPayload(ctx, userID)
	if errors.Is(err, store.ErrNotQueued) {
		// Lock held, payload gone. Genuinely inconsistent — the one case that
		// earns a 409.
		return nil, ErrInconsistentState
	}
	if err != nil {
		return nil, fmt.Errorf("read payload %s: %w", userID, err)
	}

	// The score is the source of truth for joined_at, not the payload copy —
	// O(1) via ZSCORE, which is what the member/payload split buys (04 §3.4).
	joinedAt, err := s.store.JoinedAt(ctx, userID, payload.Hex)
	if errors.Is(err, store.ErrNotQueued) {
		return nil, ErrInconsistentState
	}
	if err != nil {
		return nil, fmt.Errorf("read queue score %s: %w", userID, err)
	}

	if err := s.store.Heartbeat(ctx, userID, s.cfg.HeartbeatTTL); err != nil {
		return nil, fmt.Errorf("heartbeat %s: %w", userID, err)
	}

	ch, err := s.registry.Add(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("register notification channel %s: %w", userID, err)
	}

	obs.ReattachTotal.Inc()
	s.log.Info("re-attached", "user_id", userID, "hex", payload.Hex, "joined_at", joinedAt)

	return &JoinResult{
		Hex:           payload.Hex,
		JoinedAt:      joinedAt,
		Reattached:    true,
		Notifications: ch,
	}, nil
}

// rollbackJoin undoes a partially-completed fresh join.
//
// ClearUserState deletes searching:{id} among others, so this releases the join
// lock as well as removing the litter. Leaving the user enqueued but unlocked
// would be worse than either extreme: no worker would be told about their hex
// if RegisterHex was the step that failed, and they would wait forever.
func (s *Service) rollbackJoin(ctx context.Context, userID string, partial *JoinResult) {
	if partial != nil && partial.Hex != "" {
		if err := s.store.Dequeue(ctx, userID, partial.Hex); err != nil {
			s.log.Error("rollback dequeue failed", "user_id", userID, "err", err)
		}
	}
	if err := s.store.ClearUserState(ctx, userID); err != nil {
		s.log.Error("rollback clear state failed", "user_id", userID, "err", err)
	}
	s.registry.Remove(ctx, userID)
}

// Leave removes the user from the queue and closes their stream. Idempotent.
//
// Also serves the "exit" option on the exhausted prompt — exiting is
// behaviourally identical to leaving, which is why there is no /decision
// endpoint (04 §4.1).
//
// A DROPPED CONNECTION MUST NOT CALL THIS (invariant 7). Closing the stream
// leaves hb:{user_id} to lapse on its own 30s TTL so a reconnecting client can
// resume its queue position; dequeuing immediately would mean a rolling deploy
// silently drops every searcher mid-search.
func (s *Service) Leave(ctx context.Context, userID string) error {
	// The hex is needed for ZREM and lives only in the payload, so read it
	// first. If it is already gone, still clear everything else.
	payload, err := s.store.GetPayload(ctx, userID)
	switch {
	case err == nil:
		if err := s.store.Dequeue(ctx, userID, payload.Hex); err != nil {
			return fmt.Errorf("dequeue %s: %w", userID, err)
		}
	case errors.Is(err, store.ErrNotQueued):
		// Payload expired or the user already left. Not an error — Leave is
		// called on every stream teardown and must tolerate being late.
	default:
		return fmt.Errorf("read payload %s: %w", userID, err)
	}

	if err := s.store.ClearUserState(ctx, userID); err != nil {
		return fmt.Errorf("clear state %s: %w", userID, err)
	}
	s.registry.Remove(ctx, userID)

	s.log.Info("left queue", "user_id", userID)
	return nil
}

// Detach closes the user's stream WITHOUT dequeuing them.
//
// INVARIANT 7, expressed as an API rather than a comment. A dropped connection
// is not a leave: hb:{user_id} is left to lapse on its own 30s TTL so a
// reconnecting client can resume the same queue position and the same rung of
// the attempt ladder. Dequeuing here would mean a rolling deploy silently drops
// every searcher mid-search — the hazard 04 §2.2 exists to close.
//
// Use Leave when the user actually left. Use Detach when the connection did.
func (s *Service) Detach(ctx context.Context, userID string) {
	s.registry.Remove(ctx, userID)
}

// MarkDelivered records that a match reached the user over SSE, so the
// Notification Service skips a redundant push (04 §5.3).
//
// Here rather than in the handler so the handler holds no Redis dependency.
// Best-effort: losing the marker costs a duplicate notification, which is
// cosmetic rather than incorrect.
func (s *Service) MarkDelivered(ctx context.Context, sessionID string) error {
	if err := s.store.MarkDelivered(ctx, sessionID, s.cfg.DeliveredTTL); err != nil {
		return fmt.Errorf("mark delivered %s: %w", sessionID, err)
	}
	return nil
}

// Heartbeat refreshes the liveness key (04 §4.8).
//
// Required because SSE has no protocol-level ping/pong, so the client POSTs
// this every 10s against a 30s TTL — two missed beats before the reaper evicts.
func (s *Service) Heartbeat(ctx context.Context, userID string) error {
	if err := s.store.Heartbeat(ctx, userID, s.cfg.HeartbeatTTL); err != nil {
		return fmt.Errorf("heartbeat %s: %w", userID, err)
	}
	return nil
}

// Status backs the polling fallback for clients that cannot hold a stream
// (04 §4.7) and for recovering from a dropped Pub/Sub nudge (04 §5.1).
//
// Reports "matched" from matched:{user_id}, written by the engine at commit.
// Without that key this could never answer "matched" at all: commit clears the
// payload and queue entry, so a matched user would be indistinguishable from
// one who never joined. 04 §5.1 justifies fire-and-forget Pub/Sub on the
// grounds that a dropped message costs only latency because the client "falls
// back to polling and still finds its session" — that key is what makes the
// claim true (added 2026-09-22).
//
// Checks the queue first because searching is the overwhelmingly common case,
// keeping the hot path to one round trip.
func (s *Service) Status(ctx context.Context, userID string) (*models.StatusResponse, error) {
	payload, err := s.store.GetPayload(ctx, userID)
	if errors.Is(err, store.ErrNotQueued) {
		// No queue entry. Either they were matched and cleared, or they were
		// never here.
		return s.matchedOrNotFound(ctx, userID)
	}
	if err != nil {
		return nil, fmt.Errorf("read payload %s: %w", userID, err)
	}

	joinedAt, err := s.store.JoinedAt(ctx, userID, payload.Hex)
	if errors.Is(err, store.ErrNotQueued) {
		// Payload outlived the ZSET member — a commit landing between the two
		// reads is the normal cause.
		return s.matchedOrNotFound(ctx, userID)
	}
	if err != nil {
		return nil, fmt.Errorf("read queue score %s: %w", userID, err)
	}

	now, err := s.store.Now(ctx)
	if err != nil {
		return nil, fmt.Errorf("redis time: %w", err)
	}

	prompted, err := s.store.IsPrompted(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("read prompted %s: %w", userID, err)
	}

	return &models.StatusResponse{
		State:    StateSearching,
		Hex:      payload.Hex,
		JoinedAt: joinedAt,
		Attempt:  s.attempt(now, joinedAt),
		Prompted: prompted,
	}, nil
}

// matchedOrNotFound distinguishes "matched and cleared" from "never here".
//
// Only reachable once the queue entry is gone, so it costs an extra round trip
// exactly in the uncommon case.
func (s *Service) matchedOrNotFound(ctx context.Context, userID string) (*models.StatusResponse, error) {
	sessionID, err := s.store.MatchedSession(ctx, userID)
	if errors.Is(err, store.ErrNotMatched) {
		return &models.StatusResponse{State: StateNotFound}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read matched session %s: %w", userID, err)
	}
	return &models.StatusResponse{State: StateMatched, SessionID: sessionID}, nil
}

// attempt derives the ladder position from elapsed wait (04 §5.1).
//
// INVARIANT 9: derived from the ZSET score, never stored. A stored counter
// double-increments on lease expiry and worker retry — both NORMAL events here
// — which would silently skip score floors.
func (s *Service) attempt(now, joinedAt int64) int {
	tick := int64(s.cfg.BatchTick.Seconds())
	if tick <= 0 {
		// Config does not currently validate BatchTick > 0, and integer
		// division by zero panics. Degrade instead of taking the process down.
		return 1
	}

	elapsed := now - joinedAt
	if elapsed < 0 {
		// Only reachable if joinedAt did not come from Redis TIME.
		elapsed = 0
	}
	return int(elapsed/tick) + 1
}

// Overnight enrolls the user in the 4 AM batch, then leaves the live queue.
//
// CARRIES THE RES-7 HEX, NOT A RES-5 CELL (decided 2026-09-22, amending
// 04 §14.1). Pooling cannot produce a resolution-5 cell: the payload strips
// lat/lng (04 §3.3), and res-7 to res-5 conversion is unreliable because H3
// parents do not cleanly contain their children. That is the same geometry
// that ruled out hierarchical roll-up (decision 23), and partitioning the
// overnight pool by parent cell would reintroduce the boundary-stranding
// problem it was rejected for. The batch expands k-rings from res 7 instead.
//
// Pooling holds no Postgres connection (invariant 3), so it emits a Kafka event
// and Spring Boot performs the insert. Enrollment is not latency-sensitive.
func (s *Service) Overnight(ctx context.Context, userID string) error {
	// Gate first: /overnight is only valid after the engine has exhausted every
	// ring. Ungated, a user could call it at t=5s and skip the live search
	// entirely. prompted:{user_id} already exists as the EXHAUSTED idempotency
	// guard — one key, two purposes, no new state (04 §4.1).
	prompted, err := s.store.IsPrompted(ctx, userID)
	if err != nil {
		return fmt.Errorf("read prompted %s: %w", userID, err)
	}
	if !prompted {
		return ErrNotPrompted
	}

	// The hex is the user's own home cell, already derived at join from
	// coordinates the server converted itself — never client-supplied.
	payload, err := s.store.GetPayload(ctx, userID)
	if errors.Is(err, store.ErrNotQueued) {
		return ErrNotQueued
	}
	if err != nil {
		return fmt.Errorf("read payload %s: %w", userID, err)
	}

	now, err := s.store.Now(ctx)
	if err != nil {
		return fmt.Errorf("redis time: %w", err)
	}

	// Emit BEFORE leaving. If Leave succeeded and the publish then failed, the
	// user would have given up their live search without being enrolled
	// anywhere — the one ordering that loses them entirely.
	if err := s.events.Publish(ctx, events.TopicOvernightEnrolled, userID, events.OvernightEnrolled{
		UserID:     userID,
		H3Res7:     payload.Hex,
		EnrolledAt: now,
	}); err != nil {
		return fmt.Errorf("publish overnight enrollment %s: %w", userID, err)
	}

	obs.PromptChoiceTotal.WithLabelValues("overnight").Inc()
	s.log.Info("enrolled overnight", "user_id", userID, "hex", payload.Hex)

	return s.Leave(ctx, userID)
}
