package scoring

// Effective applies the distance penalty for the ring a candidate was found in
// (04 §6.3).
//
//	effective_score(A,B) = raw_score(A,B) − distance_penalty[ring_of(B)]
//
// Distance is a real cost to the user, so a distant candidate must be BETTER to
// be worth taking. Applied per candidate and BEFORE the sort, which is the
// whole point: it changes the ORDER greedy walks, not just who survives.
//
// A floor could never do this. A floor only truncates a list that is already
// sorted by raw score, so it can never prefer a close-but-good match over a
// far-but-slightly-better one. It also judges a whole batch by one number,
// rejecting a good nearby candidate because a strict pass happened to be
// scheduled — which then forms anyway 15 seconds later (04 §6.3).
//
// Both the greedy sort and the score floor operate on the result of this,
// never on the raw score.
func Effective(raw float64, ring int, penalties []float64) float64 {
	if len(penalties) == 0 {
		return raw
	}

	// Clamp defensively. Config validates len(DISTANCE_PENALTY) == MAX_K+1, so
	// an out-of-range ring should be impossible — but indexing a slice out of
	// bounds panics, and a panic in a worker goroutine takes the whole engine
	// down rather than failing one hex.
	if ring < 0 {
		ring = 0
	}
	if ring >= len(penalties) {
		ring = len(penalties) - 1
	}
	return raw - penalties[ring]
}
