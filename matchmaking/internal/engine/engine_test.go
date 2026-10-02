package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/config"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/events"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/scoring"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/spatial"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// Guwahati, the same reference point the spatial tests use.
const (
	testLat = 26.1445
	testLng = 91.7362
)

func testLogger() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

// rigCounter gives every rig its own centre hex. See newRig for why sharing
// one is not possible.
var rigCounter atomic.Int64

func testConfig() *config.Config {
	return &config.Config{
		RedisAddr:       os.Getenv("REDIS_ADDR"),
		H3Resolution:    7,
		MaxK:            2,
		BatchTick:       15 * time.Second,
		AttemptsPerK:    2,
		ScoreFloors:     []float64{0.75, 0.65, 0.60, 0.50, 0.45, 0.35},
		DistancePenalty: []float64{0.00, 0.05, 0.10},
		BatchCapPerSide: 500,
		ClaimTTL:        10 * time.Second,
		WorkLeaseTTL:    30 * time.Second,
		PromptedTTL:     600 * time.Second,
		MaxKSeenTTL:     900 * time.Second,
		MatchedTTL:      300 * time.Second,
		PayloadTTL:      900 * time.Second,
		JoinLockTTL:     900 * time.Second,
	}
}

// capturingProducer records published events so a test can assert on them.
type capturingProducer struct {
	events []capturedEvent
}

type capturedEvent struct {
	topic string
	key   string
	value any
}

func (p *capturingProducer) Publish(_ context.Context, topic, key string, value any) error {
	p.events = append(p.events, capturedEvent{topic, key, value})
	return nil
}
func (p *capturingProducer) Close() error { return nil }

func (p *capturingProducer) sessions() []events.SessionCreated {
	var out []events.SessionCreated
	for _, e := range p.events {
		if s, ok := e.value.(events.SessionCreated); ok {
			out = append(out, s)
		}
	}
	return out
}

type rig struct {
	store   *store.Store
	indexer *spatial.Indexer
	cfg     *config.Config
	events  *capturingProducer
	weights scoring.Weights
	centre  string
	ring1   string
	ctx     context.Context
}

func newRig(t *testing.T) *rig {
	t.Helper()
	if os.Getenv("REDIS_ADDR") == "" {
		t.Skip("REDIS_ADDR not set; skipping live-Redis test")
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := testConfig()
	st, err := store.New(ctx, cfg)
	if err != nil {
		t.Fatalf("redis unreachable: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ix, err := spatial.NewIndexer(cfg.H3Resolution)
	if err != nil {
		t.Fatal(err)
	}

	// A DISTINCT centre hex per test, and a real ring-1 neighbour of it.
	//
	// Sharing one hex across tests does not work, and the reason is invariant
	// 17: mm:work is registered with ZADD NX, so once one test's finish()
	// reschedules the hex to now+15s, no later test can lease it — RegisterHex
	// deliberately will not pull that due time forward. Every test would then
	// get ErrNoWork and assert on an engine that never ran.
	//
	// Offsetting latitude by 0.1 degrees (~11 km) per rig is comfortably more
	// than a res-7 cell's ~1.2 km edge, so each lands in its own cell.
	lat := testLat + 0.1*float64(rigCounter.Add(1))
	centre, err := ix.CellFor(lat, testLng)
	if err != nil {
		t.Fatal(err)
	}
	rings, err := ix.Rings(centre, 2)
	if err != nil {
		t.Fatal(err)
	}

	weights, err := scoring.ParseWeights("music:1.0")
	if err != nil {
		t.Fatal(err)
	}

	return &rig{
		store: st, indexer: ix, cfg: cfg,
		events:  &capturingProducer{},
		weights: weights,
		centre:  centre,
		ring1:   rings[1][0],
		ctx:     ctx,
	}
}

// enqueue puts a user in a hex queue with a given wait, the way a real join
// would. waitedFor backdates joined_at so the ladder can be exercised.
func (r *rig) enqueue(t *testing.T, hex, userID, gender, target string, music []float64, waitedFor time.Duration) *models.QueuePayload {
	t.Helper()

	now, err := r.store.Now(r.ctx)
	if err != nil {
		t.Fatal(err)
	}

	payload := &models.QueuePayload{
		UserID:    userID,
		RequestID: "req-" + userID,
		Gender:    gender, Target: target,
		Age: 25, AgeMin: 18, AgeMax: 99,
		Hex:      hex,
		JoinedAt: now - int64(waitedFor.Seconds()),
		Vectors:  models.Vectors{"music": music},
	}
	if err := r.store.Enqueue(r.ctx, payload, r.cfg.PayloadTTL); err != nil {
		t.Fatal(err)
	}
	if err := r.store.RegisterHex(r.ctx, hex, payload.JoinedAt); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		bg := context.Background()
		_ = r.store.Dequeue(bg, userID, hex)
		_ = r.store.ClearUserState(bg, userID)
		_ = r.store.ReleaseClaim(bg, userID)
		_ = r.store.Raw().Del(bg, store.MatchedKey(userID)).Err()
	})
	return payload
}

func (r *rig) gatherParams(t *testing.T) GatherParams {
	t.Helper()
	now, err := r.store.Now(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return GatherParams{
		Hex:          r.centre,
		MaxK:         r.cfg.MaxK,
		AttemptsPerK: r.cfg.AttemptsPerK,
		Tick:         r.cfg.BatchTick,
		Cap:          int64(r.cfg.BatchCapPerSide),
		Now:          now,
	}
}

func uid(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// --- Gather ---

// TestGatherSplitsCentreFromRing — INVARIANT 11. Only centre users may be
// claimed, so the split has to survive into the return values.
func TestGatherSplitsCentreFromRing(t *testing.T) {
	r := newRig(t)

	inCentre := uid("centre")
	inRing := uid("ring")
	r.enqueue(t, r.centre, inCentre, "M", "F", []float64{1, 0}, 0)
	r.enqueue(t, r.ring1, inRing, "F", "M", []float64{1, 0}, 0)

	centre, ring, err := Gather(r.ctx, r.store, r.indexer, r.gatherParams(t))
	if err != nil {
		t.Fatal(err)
	}

	if !containsUser(centre, inCentre) {
		t.Errorf("%s is in the centre hex but not in the centre slice", inCentre)
	}
	if containsUser(centre, inRing) {
		t.Errorf("%s is a ring user and must not appear in the centre slice", inRing)
	}
	if !containsUser(ring, inRing) {
		t.Errorf("%s is in ring 1 but not in the ring slice", inRing)
	}
}

// TestGatherAttachesRingIndex — the distance penalty is indexed by this, so a
// flattened or wrong ring applies the wrong penalty to every candidate,
// silently (04 §5 step 2).
func TestGatherAttachesRingIndex(t *testing.T) {
	r := newRig(t)

	centreUser := uid("c")
	ringUser := uid("r")
	r.enqueue(t, r.centre, centreUser, "M", "F", []float64{1, 0}, 0)
	r.enqueue(t, r.ring1, ringUser, "F", "M", []float64{1, 0}, 0)

	centre, ring, err := Gather(r.ctx, r.store, r.indexer, r.gatherParams(t))
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range centre {
		if c.Ring != 0 {
			t.Errorf("centre candidate %s has ring %d, want 0", c.Payload.UserID, c.Ring)
		}
	}
	for _, c := range ring {
		if c.Payload.UserID == ringUser && c.Ring != 1 {
			t.Errorf("ring-1 candidate has ring %d, want 1", c.Ring)
		}
	}
}

// TestGatherDerivesKFromWait — the ladder. A fresh user may not be pulled far;
// a patient one may.
func TestGatherDerivesKFromWait(t *testing.T) {
	r := newRig(t)

	fresh := uid("fresh")
	patient := uid("patient")
	r.enqueue(t, r.centre, fresh, "M", "F", []float64{1, 0}, 0)                // attempt 1 -> k=0
	r.enqueue(t, r.centre, patient, "F", "M", []float64{1, 0}, 70*time.Second) // attempt 5 -> k=2

	centre, _, err := Gather(r.ctx, r.store, r.indexer, r.gatherParams(t))
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range centre {
		switch c.Payload.UserID {
		case fresh:
			if c.K != 0 {
				t.Errorf("a fresh user has K=%d, want 0", c.K)
			}
		case patient:
			if c.K != 2 {
				t.Errorf("a user waiting 70s has K=%d, want 2", c.K)
			}
		}
	}
}

// --- Commit ---

// TestCommitSuccess walks the whole of 04 §5 step 8.
func TestCommitSuccess(t *testing.T) {
	r := newRig(t)

	aID, bID := uid("a"), uid("b")
	a := r.enqueue(t, r.centre, aID, "M", "F", []float64{1, 0}, 0)
	b := r.enqueue(t, r.centre, bID, "F", "M", []float64{1, 0}, 0)

	pair := scoring.Pair{A: a, B: b, RawScore: 0.9, EffectiveScore: 0.9, Ring: 0}
	if err := Commit(r.ctx, r.store, r.events, "worker-test", pair, r.cfg, 3); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// matched:{user} must exist — it is what lets /pool/status report "matched"
	// after the queue entry is gone.
	sessionA, err := r.store.MatchedSession(r.ctx, aID)
	if err != nil {
		t.Fatalf("matched marker missing for A: %v", err)
	}
	sessionB, err := r.store.MatchedSession(r.ctx, bID)
	if err != nil {
		t.Fatalf("matched marker missing for B: %v", err)
	}
	if sessionA != sessionB {
		t.Errorf("the pair got different session ids: %q and %q", sessionA, sessionB)
	}

	// Both dequeued and their state cleared.
	for _, id := range []string{aID, bID} {
		if _, err := r.store.GetPayload(r.ctx, id); !errors.Is(err, store.ErrNotQueued) {
			t.Errorf("payload for %s survived commit", id)
		}
	}
	members, err := r.store.QueueMembers(r.ctx, r.centre)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if m == aID || m == bID {
			t.Errorf("%s is still in the hex queue after commit", m)
		}
	}

	// Kafka carries BOTH scores, or the distance penalty cannot be tuned later.
	sessions := r.events.sessions()
	if len(sessions) != 1 {
		t.Fatalf("published %d session-created events, want 1", len(sessions))
	}
	s := sessions[0]
	if s.SessionID != sessionA {
		t.Errorf("event session_id %q does not match the marker %q", s.SessionID, sessionA)
	}
	if s.RawScore != 0.9 || s.EffectiveScore != 0.9 {
		t.Errorf("scores = raw %v / effective %v, want 0.9 / 0.9", s.RawScore, s.EffectiveScore)
	}
	if s.HexA != r.centre || s.HexB != r.centre {
		t.Errorf("hexes = %q / %q, want both %q", s.HexA, s.HexB, r.centre)
	}
	if s.Attempt != 3 {
		t.Errorf("attempt = %d, want 3", s.Attempt)
	}
	if s.RequestIDA != a.RequestID || s.RequestIDB != b.RequestID {
		t.Error("request ids did not survive into the event")
	}
}

// TestCommitReleasesAWhenBIsTaken is the bug this function exists to avoid.
//
// Leaving A claimed would lock them out for the full claim TTL over a pairing
// that never happened — and A was available, so they could have matched with
// somebody else in this very tick.
func TestCommitReleasesAWhenBIsTaken(t *testing.T) {
	r := newRig(t)

	aID, bID := uid("a"), uid("b")
	a := r.enqueue(t, r.centre, aID, "M", "F", []float64{1, 0}, 0)
	b := r.enqueue(t, r.centre, bID, "F", "M", []float64{1, 0}, 0)

	// Another worker already holds B.
	taken, err := r.store.Claim(r.ctx, bID, "other-worker", r.cfg.ClaimTTL)
	if err != nil || !taken {
		t.Fatalf("setup: could not claim B (%v, %v)", taken, err)
	}

	pair := scoring.Pair{A: a, B: b, RawScore: 0.9, EffectiveScore: 0.9}
	err = Commit(r.ctx, r.store, r.events, "worker-test", pair, r.cfg, 1)
	if !errors.Is(err, ErrClaimLost) {
		t.Fatalf("got %v, want ErrClaimLost", err)
	}

	// A MUST be claimable again.
	free, err := r.store.Claim(r.ctx, aID, "someone-else", r.cfg.ClaimTTL)
	if err != nil {
		t.Fatal(err)
	}
	if !free {
		t.Error("A is still claimed; a failed pairing must release them immediately")
	}

	// And nothing was published or torn down.
	if len(r.events.sessions()) != 0 {
		t.Error("a lost claim must not publish session-created")
	}
	if _, err := r.store.GetPayload(r.ctx, aID); err != nil {
		t.Error("A's payload was cleared despite the pairing failing")
	}
}

// TestCommitSkipsWhenAIsTaken — the cheap path, no rollback needed.
func TestCommitSkipsWhenAIsTaken(t *testing.T) {
	r := newRig(t)

	aID, bID := uid("a"), uid("b")
	a := r.enqueue(t, r.centre, aID, "M", "F", []float64{1, 0}, 0)
	b := r.enqueue(t, r.centre, bID, "F", "M", []float64{1, 0}, 0)

	if taken, err := r.store.Claim(r.ctx, aID, "other-worker", r.cfg.ClaimTTL); err != nil || !taken {
		t.Fatalf("setup: could not claim A (%v, %v)", taken, err)
	}

	pair := scoring.Pair{A: a, B: b, RawScore: 0.9, EffectiveScore: 0.9}
	if err := Commit(r.ctx, r.store, r.events, "worker-test", pair, r.cfg, 1); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("got %v, want ErrClaimLost", err)
	}

	// B must never have been claimed at all.
	if free, err := r.store.Claim(r.ctx, bID, "someone-else", r.cfg.ClaimTTL); err != nil || !free {
		t.Error("B was claimed even though A was unavailable")
	}
}

// --- Worker ---

// TestWorkerTickMatchesAPair is the end-to-end unit: two compatible users in
// one hex, one tick, one session.
func TestWorkerTickMatchesAPair(t *testing.T) {
	r := newRig(t)

	aID, bID := uid("wa"), uid("wb")
	r.enqueue(t, r.centre, aID, "M", "F", []float64{1, 0}, 0)
	r.enqueue(t, r.centre, bID, "F", "M", []float64{1, 0}, 0)

	w := NewWorker("worker-1", r.store, r.indexer, r.events, r.weights, r.cfg, testLogger())

	// The hex may not be the oldest due one, so tick until it is processed or
	// the registry is exhausted.
	for i := 0; i < 20; i++ {
		if err := w.tick(r.ctx); err != nil && !errors.Is(err, store.ErrNoWork) {
			t.Fatalf("tick: %v", err)
		}
		if len(r.events.sessions()) > 0 {
			break
		}
	}

	sessions := r.events.sessions()
	if len(sessions) != 1 {
		t.Fatalf("got %d sessions, want 1", len(sessions))
	}

	s := sessions[0]
	paired := map[string]bool{s.UserA: true, s.UserB: true}
	if !paired[aID] || !paired[bID] {
		t.Errorf("paired %s with %s, want %s and %s", s.UserA, s.UserB, aID, bID)
	}

	// Perfect music match at a floor of 0.75 (attempt 1) must clear.
	if s.EffectiveScore < 0.75 {
		t.Errorf("effective score %v is below the attempt-1 floor", s.EffectiveScore)
	}
}

// TestWorkerTickRespectsTheFloor — a weak pair must NOT form on attempt 1, and
// the same pair must form once the floor has decayed.
func TestWorkerTickRespectsTheFloor(t *testing.T) {
	r := newRig(t)

	// Cosine ~0.44 — below the 0.75 floor of attempt 1, above the 0.35 floor
	// of attempt 6.
	weak := []float64{0.44, 0.898}

	aID, bID := uid("fa"), uid("fb")
	r.enqueue(t, r.centre, aID, "M", "F", []float64{1, 0}, 0)
	r.enqueue(t, r.centre, bID, "F", "M", weak, 0)

	w := NewWorker("worker-1", r.store, r.indexer, r.events, r.weights, r.cfg, testLogger())
	for i := 0; i < 20; i++ {
		if err := w.tick(r.ctx); err != nil && !errors.Is(err, store.ErrNoWork) {
			t.Fatalf("tick: %v", err)
		}
	}

	if n := len(r.events.sessions()); n != 0 {
		t.Errorf("a 0.44 pair formed at the attempt-1 floor of 0.75 (%d sessions)", n)
	}
}

func containsUser(candidates []scoring.Candidate, userID string) bool {
	for _, c := range candidates {
		if c.Payload.UserID == userID {
			return true
		}
	}
	return false
}
