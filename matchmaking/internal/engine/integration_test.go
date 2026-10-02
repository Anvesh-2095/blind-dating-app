package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/scoring"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// T14 — the ten scenarios from TASKS.md, against live Redis.
//
// These exercise the whole engine loop rather than individual functions, and
// each one pins a specific invariant that would otherwise fail silently.

// drainWork keeps ticking until the hex has been processed or the registry is
// empty, so a test does not depend on which hex happens to be due first.
func (r *rig) drainWork(t *testing.T, w *Worker, maxTicks int) {
	t.Helper()
	for i := 0; i < maxTicks; i++ {
		err := w.tick(r.ctx)
		if errors.Is(err, store.ErrNoWork) {
			return
		}
		if err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
	}
}

func (r *rig) newWorker(id string) *Worker {
	return NewWorker(id, r.store, r.indexer, r.events, r.weights, r.cfg, testLogger())
}

func (r *rig) stillQueued(t *testing.T, hex, userID string) bool {
	t.Helper()
	members, err := r.store.QueueMembers(r.ctx, hex)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if m == userID {
			return true
		}
	}
	return false
}

// Scenario 1 — two compatible users in the same hex form a pair.
func TestIntegrationCompatiblePairForms(t *testing.T) {
	r := newRig(t)

	a, b := uid("s1a"), uid("s1b")
	r.enqueue(t, r.centre, a, "M", "F", []float64{1, 0}, 0)
	r.enqueue(t, r.centre, b, "F", "M", []float64{1, 0}, 0)

	r.drainWork(t, r.newWorker("w1"), 20)

	sessions := r.events.sessions()
	if len(sessions) != 1 {
		t.Fatalf("got %d session-created events, want 1", len(sessions))
	}
	if r.stillQueued(t, r.centre, a) || r.stillQueued(t, r.centre, b) {
		t.Error("both users must be dequeued once matched")
	}
	for _, id := range []string{a, b} {
		if _, err := r.store.MatchedSession(r.ctx, id); err != nil {
			t.Errorf("matched marker missing for %s: %v", id, err)
		}
	}
}

// Scenario 2 — incompatible gender/target never pairs, and both stay queued.
func TestIntegrationIncompatibleGenderDoesNotPair(t *testing.T) {
	r := newRig(t)

	a, b := uid("s2a"), uid("s2b")
	// Both seeking F, so neither satisfies the other.
	r.enqueue(t, r.centre, a, "M", "F", []float64{1, 0}, 0)
	r.enqueue(t, r.centre, b, "M", "F", []float64{1, 0}, 0)

	r.drainWork(t, r.newWorker("w1"), 20)

	if n := len(r.events.sessions()); n != 0 {
		t.Errorf("got %d sessions, want 0", n)
	}
	if !r.stillQueued(t, r.centre, a) || !r.stillQueued(t, r.centre, b) {
		t.Error("an unmatched user must stay queued")
	}
}

// Scenario 3 — the seen list blocks a re-pairing in either direction.
func TestIntegrationSeenListBlocksPair(t *testing.T) {
	r := newRig(t)

	a, b := uid("s3a"), uid("s3b")
	pa := r.enqueue(t, r.centre, a, "M", "F", []float64{1, 0}, 0)
	r.enqueue(t, r.centre, b, "F", "M", []float64{1, 0}, 0)

	// Re-write A's payload with B already seen.
	pa.Seen = []string{b}
	if err := r.store.Enqueue(r.ctx, pa, r.cfg.PayloadTTL); err != nil {
		t.Fatal(err)
	}

	r.drainWork(t, r.newWorker("w1"), 20)

	if n := len(r.events.sessions()); n != 0 {
		t.Errorf("got %d sessions, want 0 — these two were paired recently", n)
	}
}

// Scenario 4 — the floor decays. A weak pair is refused at attempt 1 and
// accepted at attempt 6.
func TestIntegrationFloorDecays(t *testing.T) {
	// cos ~= 0.44: below the 0.75 floor of attempt 1, above the 0.35 of
	// attempt 6.
	weak := []float64{0.44, 0.898}

	t.Run("refused at attempt 1", func(t *testing.T) {
		r := newRig(t)
		a, b := uid("s4a"), uid("s4b")
		r.enqueue(t, r.centre, a, "M", "F", []float64{1, 0}, 0)
		r.enqueue(t, r.centre, b, "F", "M", weak, 0)

		r.drainWork(t, r.newWorker("w1"), 20)

		if n := len(r.events.sessions()); n != 0 {
			t.Errorf("a 0.44 pair formed at the attempt-1 floor of 0.75 (%d sessions)", n)
		}
	})

	t.Run("accepted at attempt 6", func(t *testing.T) {
		r := newRig(t)
		a, b := uid("s4c"), uid("s4d")
		// 80s of wait puts the oldest candidate on attempt 6, floor 0.35.
		r.enqueue(t, r.centre, a, "M", "F", []float64{1, 0}, 80*time.Second)
		r.enqueue(t, r.centre, b, "F", "M", weak, 80*time.Second)

		r.drainWork(t, r.newWorker("w1"), 20)

		if n := len(r.events.sessions()); n != 1 {
			t.Errorf("got %d sessions, want 1 — the floor has decayed to 0.35", n)
		}
	})
}

// Scenario 5 — THE DISTANCE PENALTY REORDERS.
//
// A same-hex candidate at 0.62 must beat an adjacent-hex candidate at 0.63,
// because 0.63 − 0.05 = 0.58 < 0.62. A floor could never express this: it only
// truncates a list already sorted by raw score.
func TestIntegrationRingPenaltyReorders(t *testing.T) {
	r := newRig(t)

	// Everyone waits 40s so all three sit on attempt 3 (k=1, floor 0.60),
	// which is the worked example in 04 §6.3.
	const waited = 40 * time.Second

	me := uid("s5me")
	near := uid("s5near")
	far := uid("s5far")

	r.enqueue(t, r.centre, me, "F", "M", []float64{1, 0}, waited)
	r.enqueue(t, r.centre, near, "M", "F", vecFor(0.62), waited)
	r.enqueue(t, r.ring1, far, "M", "F", vecFor(0.63), waited)

	r.drainWork(t, r.newWorker("w1"), 20)

	sessions := r.events.sessions()
	if len(sessions) != 1 {
		t.Fatalf("got %d sessions, want 1", len(sessions))
	}

	s := sessions[0]
	partner := s.UserB
	if s.UserB == me {
		partner = s.UserA
	}
	if partner != near {
		t.Errorf("paired with %s, want the same-hex candidate %s: 0.63 at ring 1 "+
			"becomes 0.58 effective, which loses to 0.62 at ring 0", partner, near)
	}
	if s.Ring != 0 {
		t.Errorf("ring = %d, want 0", s.Ring)
	}
	// Both scores must survive, or the penalty cannot be tuned later.
	if s.RawScore == s.EffectiveScore && s.Ring != 0 {
		t.Error("raw and effective score are identical at a non-zero ring")
	}
}

// Scenario 6 — the symmetry rule. A patient user at k=2 may not be paired with
// a fresh user two rings away who has not agreed to that reach.
func TestIntegrationSymmetryRuleBlocksPair(t *testing.T) {
	r := newRig(t)

	rings, err := r.indexer.Rings(r.centre, 2)
	if err != nil {
		t.Fatal(err)
	}
	ring2 := rings[2][0]

	patient := uid("s6p")
	fresh := uid("s6f")

	// Patient has waited into k=2; fresh is on attempt 1, k=0.
	r.enqueue(t, r.centre, patient, "F", "M", []float64{1, 0}, 70*time.Second)
	r.enqueue(t, ring2, fresh, "M", "F", []float64{1, 0}, 0)
	t.Cleanup(func() {
		_ = r.store.Raw().ZRem(context.Background(), store.WorkKey, ring2).Err()
	})

	r.drainWork(t, r.newWorker("w1"), 20)

	if n := len(r.events.sessions()); n != 0 {
		t.Errorf("got %d sessions, want 0 — the fresh user never agreed to a "+
			"two-ring reach", n)
	}
}

// Scenario 7 — CLAIM CONTENTION. Two workers racing on the same hex must
// produce exactly one pair, never two.
func TestIntegrationTwoWorkersProduceOnePair(t *testing.T) {
	r := newRig(t)

	a, b := uid("s7a"), uid("s7b")
	r.enqueue(t, r.centre, a, "M", "F", []float64{1, 0}, 0)
	r.enqueue(t, r.centre, b, "F", "M", []float64{1, 0}, 0)

	// Both workers are handed the SAME pair directly, bypassing the lease, to
	// force the claim race the lease would normally prevent.
	pa, err := r.store.GetPayload(r.ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := r.store.GetPayload(r.ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	pair := scoring.Pair{A: pa, B: pb, RawScore: 1, EffectiveScore: 1}

	var mu sync.Mutex
	var succeeded, lost int

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			err := Commit(r.ctx, r.store, &capturingProducer{}, fmt.Sprintf("w%d", n), pair, r.cfg, 1)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, ErrClaimLost):
				lost++
			default:
				t.Errorf("worker %d: unexpected error %v", n, err)
			}
		}(i)
	}
	wg.Wait()

	if succeeded != 1 {
		t.Errorf("%d workers committed the same pair, want exactly 1 "+
			"(the atomic claim is what prevents a double match)", succeeded)
	}
	if lost != 7 {
		t.Errorf("%d workers reported ErrClaimLost, want 7", lost)
	}
}

// Scenario 8 — an emptied hex is deregistered from mm:work.
//
// Done inside the FinishHex Lua script, because doing the emptiness check and
// the ZREM as two commands lets a join land between them and orphan that user
// forever (04 §4.11).
func TestIntegrationEmptyHexIsDeregistered(t *testing.T) {
	r := newRig(t)

	a, b := uid("s8a"), uid("s8b")
	r.enqueue(t, r.centre, a, "M", "F", []float64{1, 0}, 0)
	r.enqueue(t, r.centre, b, "F", "M", []float64{1, 0}, 0)

	r.drainWork(t, r.newWorker("w1"), 20)

	// The pair matched, so the queue is empty and the hex should be gone.
	if err := r.store.Raw().ZScore(r.ctx, store.WorkKey, r.centre).Err(); err == nil {
		t.Errorf("%s is still registered in mm:work after its queue emptied", r.centre)
	}
}

// Scenario 9 — a leased hex is not re-leased before its lease expires.
//
// The lease is what stops two workers processing one hex simultaneously. The
// window between "find a due hex" and "push its next-due forward" is
// milliseconds, but with many workers on a tick it is hit routinely — hence
// the single Lua script.
func TestIntegrationLeasedHexIsNotReleased(t *testing.T) {
	r := newRig(t)

	solo := uid("s9")
	r.enqueue(t, r.centre, solo, "M", "F", []float64{1, 0}, 0)

	now, err := r.store.Now(r.ctx)
	if err != nil {
		t.Fatal(err)
	}

	first, err := r.store.LeaseHex(r.ctx, now, r.cfg.WorkLeaseTTL)
	if err != nil {
		t.Fatalf("first lease failed: %v", err)
	}

	// A second lease at the same instant must not return the same hex.
	second, err := r.store.LeaseHex(r.ctx, now, r.cfg.WorkLeaseTTL)
	if err == nil && second == first {
		t.Errorf("hex %s was leased twice without the lease expiring", first)
	}
	if err != nil && !errors.Is(err, store.ErrNoWork) {
		t.Fatalf("second lease: %v", err)
	}
}

// Scenario 10 — EXHAUSTION, published EXACTLY ONCE.
//
// The idempotency guard is the point: a prompted user stays queued and is
// re-evaluated every tick, so without SET NX the prompt would re-publish
// forever (04 §5.1).
func TestIntegrationExhaustedPublishedOnce(t *testing.T) {
	r := newRig(t)

	// One user, waited past the whole ladder, with nobody to match.
	lonely := uid("s10")
	r.enqueue(t, r.centre, lonely, "M", "F", []float64{1, 0}, 100*time.Second)

	// Subscribe before ticking so no publish is missed.
	sub := r.store.Raw().Subscribe(r.ctx, store.NotifyChannel(lonely))
	t.Cleanup(func() { _ = sub.Close() })
	if _, err := sub.Receive(r.ctx); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	received := make(chan models.Notification, 8)
	go func() {
		for msg := range sub.Channel() {
			var n models.Notification
			if err := json.Unmarshal([]byte(msg.Payload), &n); err == nil {
				received <- n
			}
		}
	}()

	// The ladder is exhausted on the clock, but maxk_seen does not exist yet,
	// so the FIRST tick must mark it and NOT prompt. Ticking repeatedly then
	// proves the guard holds.
	w := r.newWorker("w1")
	for i := 0; i < 6; i++ {
		if err := w.tick(r.ctx); err != nil && !errors.Is(err, store.ErrNoWork) {
			t.Fatalf("tick %d: %v", i, err)
		}
	}

	// prompted:{user} must be set.
	prompted, err := r.store.IsPrompted(r.ctx, lonely)
	if err != nil {
		t.Fatal(err)
	}
	if !prompted {
		t.Fatal("prompted marker was never set despite the ladder being exhausted")
	}

	// Collect everything published within a short window.
	var exhausted int
	deadline := time.After(1500 * time.Millisecond)
collect:
	for {
		select {
		case n := <-received:
			if n.Type == models.EventExhausted {
				exhausted++
			}
		case <-deadline:
			break collect
		}
	}

	if exhausted != 1 {
		t.Errorf("EXHAUSTED published %d times across 6 ticks, want exactly 1 — "+
			"the SET NX guard is what stops it re-publishing every tick", exhausted)
	}
}

// vecFor returns a vector whose cosine against {1,0} is exactly target.
func vecFor(target float64) []float64 {
	y := 0.0
	if rem := 1 - target*target; rem > 0 {
		y = math.Sqrt(rem)
	}
	return []float64{target, y}
}
