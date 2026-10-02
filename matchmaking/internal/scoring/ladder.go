package scoring

import "time"

// Attempt returns which rung of the ladder a user is on, 1-based (04 §5.1).
//
//	attempt = floor((now − joinedAt) / tick) + 1
//
// INVARIANT 9: derived from the ZSET score, never stored. A stored counter
// double-increments on lease expiry and worker retry — both NORMAL events here
// — which would silently skip score floors.
//
// Both timestamps must come from Redis TIME (invariant 1). Mixing in an app
// clock makes this number wrong by the drift between instances.
func Attempt(joinedAt, now int64, tick time.Duration) int {
	seconds := int64(tick.Seconds())
	if seconds <= 0 {
		// Config validates BATCH_TICK > 0, so this is unreachable — but
		// integer division by zero panics, and a panic in a worker goroutine
		// takes the whole engine down rather than failing one hex.
		return 1
	}

	elapsed := now - joinedAt
	if elapsed < 0 {
		// Only reachable if joinedAt did not come from Redis TIME.
		elapsed = 0
	}
	return int(elapsed/seconds) + 1
}

// RingFor returns how far a user on this attempt may search, 0..maxK (04 §7).
//
//	k = (attempt − 1) / attemptsPerK, capped at maxK
//
// With attemptsPerK=2: attempts 1-2 search k=0, 3-4 search k=1, 5-6 search k=2.
// Two passes per ring rather than one, because a single pass only sees whoever
// happened to be queued at that exact tick — the second gives a user who just
// missed out a fresh shot at the same pool before paying the distance cost of
// looking further away.
//
// Past the last rung this CLAMPS rather than growing. A user who waits past
// attempt 6 keeps being evaluated at k=maxK on the lowest floor, which is what
// lets them stay queued while deciding on the exhausted prompt (04 §7).
func RingFor(attempt, attemptsPerK, maxK int) int {
	if attemptsPerK < 1 {
		// Config validates >= 1; dividing by zero would panic the worker.
		attemptsPerK = 1
	}
	if attempt < 1 {
		attempt = 1
	}

	k := (attempt - 1) / attemptsPerK
	if k > maxK {
		return maxK
	}
	return k
}

// FloorFor returns the minimum EFFECTIVE score acceptable on this attempt
// (04 §7).
//
// Compared against the score after the distance penalty, never the raw one
// (invariant 10). Floors are monotonically non-increasing — config enforces it —
// so nothing that qualified at attempt N is ever disqualified at N+1. That
// "give ground, never take it back" property is what makes the search converge
// on somebody rather than oscillating.
//
// Past the last rung it returns the LOWEST floor rather than zero. A user
// waiting past attempt 6 keeps being evaluated at that floor while they decide
// on the exhausted prompt; dropping to zero would force-pair them at any score
// at all, and 04 §7 is explicit that below the k=max floor users go to the
// overnight batch instead of being force-paired.
func FloorFor(attempt int, floors []float64) float64 {
	if len(floors) == 0 {
		// No floor configured means accept anything, which is never what is
		// wanted here. Config validates the length, so this is unreachable.
		return 0
	}
	if attempt < 1 {
		attempt = 1
	}

	// floors[0] is attempt 1.
	if i := attempt - 1; i < len(floors) {
		return floors[i]
	}
	return floors[len(floors)-1]
}

// MaxAttempts is the last rung of the ladder.
//
// Derived from the floor count rather than configured separately: config
// already validates len(SCORE_FLOORS) == (MAX_K+1) * ATTEMPTS_PER_K, so a
// second source would be a second thing to keep in step.
//
// The engine uses this for the exhausted prompt, but attempt > MaxAttempts is
// NOT sufficient on its own — maxk_seen:{user_id} must also exist, or a user
// could be told "we searched everywhere" having never been evaluated at the
// widest ring (04 §5.1).
func MaxAttempts(floors []float64) int {
	return len(floors)
}
