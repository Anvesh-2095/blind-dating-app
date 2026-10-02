// Package scoring holds all vector maths and pair selection.
//
// Pure functions only — no Redis, no Gin, no config parsing. Everything here
// is deterministic and testable without any infrastructure, which matters
// because these are the numbers the whole product is tuned on.
package scoring

import "math"

// Cosine returns the cosine similarity of two vectors, in [-1, 1].
//
//	          a · b
//	    ─────────────────
//	     ‖a‖ × ‖b‖
//
// Measures the ANGLE between the vectors, not the distance. Two users with
// very different magnitudes — one listed five genres, another fifteen — can
// still point the same direction in trait space. Euclidean distance would
// penalise the second for having answered more questions, which is not the
// property worth matching on.
//
// NEVER RETURNS NaN. Returns 0 for nil, empty, length-mismatched, or
// zero-magnitude input.
//
// That guarantee is load-bearing, and the reason is a Go footgun: integer
// division by zero panics, but FLOAT division by zero does not — 0.0/0.0
// silently yields NaN. A zero vector (a bad embedding, an uninitialised field)
// would produce one here.
//
// A NaN escaping into the score matrix then breaks SORTING, silently: every
// comparison involving NaN is false, so both a<b and b<a are false. sort.Slice
// does not error on that, it just produces an arbitrary order — and greedy
// would walk a garbage-ordered list and pair people essentially at random,
// with nothing failing anywhere.
func Cosine(a, b []float64) float64 {
	// Length mismatch means the two users' vectors for this category were
	// produced by different schema versions. Treat as no signal rather than
	// comparing a prefix, which would silently invent a similarity.
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}

	// One pass for all three quantities: the dot product and both magnitudes.
	// This is the hot loop — at 500x500 pairs across seven categories it runs
	// roughly 1.75M times per hex per tick.
	var dot, sumA, sumB float64
	for i := range a {
		dot += a[i] * b[i]
		sumA += a[i] * a[i]
		sumB += b[i] * b[i]
	}

	// The NaN guard. Checking the sums of squares before taking square roots
	// catches the zero vector without an extra Sqrt.
	if sumA == 0 || sumB == 0 {
		return 0
	}

	sim := dot / (math.Sqrt(sumA) * math.Sqrt(sumB))

	// Belt and braces. Floating-point accumulation over long vectors can
	// overflow to +Inf, whose ratio is NaN, and can drift a hair outside
	// [-1, 1] on values that should be exactly 1. Neither should ever reach
	// the matrix.
	if math.IsNaN(sim) || math.IsInf(sim, 0) {
		return 0
	}
	return math.Max(-1, math.Min(1, sim))
}
