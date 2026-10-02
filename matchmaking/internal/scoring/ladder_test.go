package scoring

import (
	"testing"
	"time"
)

const tick = 15 * time.Second

// The shipped ladder from 04 §7.
var shippedFloors = []float64{0.75, 0.65, 0.60, 0.50, 0.45, 0.35}

// TestLadderMatchesSpecTable walks the whole of 04 §7 in one pass, so the three
// functions are checked against each other rather than in isolation.
//
//	| Attempt | Wall clock | Ring | Score floor |
//	|       1 |      0-15s |  k=0 |        0.75 |
//	|       2 |     15-30s |  k=0 |        0.65 |
//	|       3 |     30-45s |  k=1 |        0.60 |
//	|       4 |     45-60s |  k=1 |        0.50 |
//	|       5 |     60-75s |  k=2 |        0.45 |
//	|       6 |     75-90s |  k=2 |        0.35 |
func TestLadderMatchesSpecTable(t *testing.T) {
	const joinedAt = 1_700_000_000
	const attemptsPerK, maxK = 2, 2

	cases := []struct {
		elapsed     time.Duration
		wantAttempt int
		wantRing    int
		wantFloor   float64
	}{
		{0 * time.Second, 1, 0, 0.75},
		{14 * time.Second, 1, 0, 0.75},
		{15 * time.Second, 2, 0, 0.65},
		{29 * time.Second, 2, 0, 0.65},
		{30 * time.Second, 3, 1, 0.60},
		{44 * time.Second, 3, 1, 0.60},
		{45 * time.Second, 4, 1, 0.50},
		{59 * time.Second, 4, 1, 0.50},
		{60 * time.Second, 5, 2, 0.45},
		{74 * time.Second, 5, 2, 0.45},
		{75 * time.Second, 6, 2, 0.35},
		{89 * time.Second, 6, 2, 0.35},

		// Past the ladder. Ring and floor both CLAMP rather than growing or
		// dropping to zero: a prompted user stays queued and keeps being
		// evaluated at k=max on the lowest floor while they decide (04 §7).
		{90 * time.Second, 7, 2, 0.35},
		{10 * time.Minute, 41, 2, 0.35},
	}

	for _, c := range cases {
		now := joinedAt + int64(c.elapsed.Seconds())

		attempt := Attempt(joinedAt, now, tick)
		if attempt != c.wantAttempt {
			t.Errorf("after %v: attempt = %d, want %d", c.elapsed, attempt, c.wantAttempt)
		}

		if ring := RingFor(attempt, attemptsPerK, maxK); ring != c.wantRing {
			t.Errorf("after %v (attempt %d): ring = %d, want %d",
				c.elapsed, attempt, ring, c.wantRing)
		}

		if floor := FloorFor(attempt, shippedFloors); !closeTo(floor, c.wantFloor) {
			t.Errorf("after %v (attempt %d): floor = %v, want %v",
				c.elapsed, attempt, floor, c.wantFloor)
		}
	}
}

// TestFloorsAreMonotonic — INVARIANT 4. Nothing that qualified at attempt N may
// be disqualified at N+1. Config enforces this on the configured slice; this
// checks FloorFor cannot reintroduce a rise through its clamping.
func TestFloorsAreMonotonic(t *testing.T) {
	previous := FloorFor(1, shippedFloors)
	for attempt := 2; attempt <= 20; attempt++ {
		current := FloorFor(attempt, shippedFloors)
		if current > previous {
			t.Errorf("floor rose from %v at attempt %d to %v at attempt %d",
				previous, attempt-1, current, attempt)
		}
		previous = current
	}
}

// TestLadderGuardsAgainstBadConfig — each of these would panic rather than
// misbehave, and a panic in a worker goroutine kills the whole engine.
func TestLadderGuardsAgainstBadConfig(t *testing.T) {
	const joinedAt = 1_700_000_000

	// Integer division by zero.
	if got := Attempt(joinedAt, joinedAt+100, 0); got != 1 {
		t.Errorf("zero tick gave attempt %d, want a safe 1", got)
	}
	// Zero attemptsPerK degrades to ONE attempt per ring rather than
	// collapsing to the home hex, so attempt 3 maps to k=2. Returning 0 would
	// silently disable expansion entirely, which is the worse failure.
	if got := RingFor(3, 0, 2); got != 2 {
		t.Errorf("zero attemptsPerK gave ring %d, want 2 (degrades to one per ring)", got)
	}

	// A clock running backwards — only possible if joinedAt did not come from
	// Redis TIME.
	if got := Attempt(joinedAt, joinedAt-500, tick); got != 1 {
		t.Errorf("negative elapsed gave attempt %d, want 1", got)
	}

	// Nonsense attempt numbers must not index out of bounds.
	if got := RingFor(0, 2, 2); got != 0 {
		t.Errorf("attempt 0 gave ring %d, want 0", got)
	}
	if got := RingFor(-5, 2, 2); got != 0 {
		t.Errorf("negative attempt gave ring %d, want 0", got)
	}
	if got := FloorFor(0, shippedFloors); !closeTo(got, 0.75) {
		t.Errorf("attempt 0 gave floor %v, want the first floor 0.75", got)
	}
	if got := FloorFor(-5, shippedFloors); !closeTo(got, 0.75) {
		t.Errorf("negative attempt gave floor %v, want 0.75", got)
	}

	// An empty floor table would otherwise index [-1].
	if got := FloorFor(1, nil); got != 0 {
		t.Errorf("nil floors gave %v, want 0", got)
	}
}

// TestMaxAttemptsTracksTheFloorCount — derived rather than configured, so a
// longer ladder needs only SCORE_FLOORS changing.
func TestMaxAttemptsTracksTheFloorCount(t *testing.T) {
	if got := MaxAttempts(shippedFloors); got != 6 {
		t.Errorf("MaxAttempts = %d, want 6 for the shipped ladder", got)
	}
	if got := MaxAttempts(nil); got != 0 {
		t.Errorf("MaxAttempts(nil) = %d, want 0", got)
	}
	// MAX_K=3 with 2 attempts per ring would be 8 rungs.
	if got := MaxAttempts(make([]float64, 8)); got != 8 {
		t.Errorf("MaxAttempts = %d, want 8", got)
	}
}

// TestRingForRespectsMaxK — the cap is what stops attempt 7 asking for a ring
// the distance-penalty table has no entry for.
func TestRingForRespectsMaxK(t *testing.T) {
	for attempt := 1; attempt <= 30; attempt++ {
		for _, maxK := range []int{0, 1, 2, 3} {
			ring := RingFor(attempt, 2, maxK)
			if ring < 0 || ring > maxK {
				t.Errorf("RingFor(%d, 2, %d) = %d, outside 0..%d",
					attempt, maxK, ring, maxK)
			}
		}
	}

	// MAX_K=0 means never leave the home hex, whatever the wait.
	if got := RingFor(99, 2, 0); got != 0 {
		t.Errorf("with maxK=0 got ring %d, want 0", got)
	}
}
