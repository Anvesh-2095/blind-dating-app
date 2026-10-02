package scoring

import (
	"math"
	"testing"
)

// epsilon for float comparison. Cosine involves two square roots and a
// division, so exact equality is not a reasonable assertion.
const epsilon = 1e-9

func closeTo(got, want float64) bool {
	return math.Abs(got-want) < epsilon
}

func TestCosine(t *testing.T) {
	cases := []struct {
		name string
		a, b []float64
		want float64
	}{
		// --- the maths ---
		{"identical vectors", []float64{1, 2, 3}, []float64{1, 2, 3}, 1},
		{"same direction, different magnitude", []float64{1, 2, 3}, []float64{2, 4, 6}, 1},
		{"orthogonal", []float64{1, 0}, []float64{0, 1}, 0},
		{"opposite", []float64{1, 2}, []float64{-1, -2}, -1},
		{"partial overlap", []float64{1, 1}, []float64{1, 0}, math.Sqrt2 / 2},

		// --- the NaN guards ---
		// Each of these would otherwise produce NaN or panic, and a NaN in the
		// matrix breaks sorting silently rather than failing.
		{"both nil", nil, nil, 0},
		{"a nil", nil, []float64{1, 2}, 0},
		{"b nil", []float64{1, 2}, nil, 0},
		{"both empty", []float64{}, []float64{}, 0},
		{"zero vector a", []float64{0, 0, 0}, []float64{1, 2, 3}, 0},
		{"zero vector b", []float64{1, 2, 3}, []float64{0, 0, 0}, 0},
		{"both zero vectors", []float64{0, 0}, []float64{0, 0}, 0},

		// Different schema versions would otherwise be compared on a prefix,
		// silently inventing a similarity.
		{"length mismatch, a longer", []float64{1, 2, 3}, []float64{1, 2}, 0},
		{"length mismatch, b longer", []float64{1, 2}, []float64{1, 2, 3}, 0},

		// --- poisoned input ---
		{"NaN in input", []float64{math.NaN(), 1}, []float64{1, 1}, 0},
		{"Inf in input", []float64{math.Inf(1), 1}, []float64{1, 1}, 0},
		{"negative Inf in input", []float64{math.Inf(-1), 1}, []float64{1, 1}, 0},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Cosine(c.a, c.b)

			// The contract, asserted before the value: never NaN.
			if math.IsNaN(got) {
				t.Fatalf("Cosine returned NaN; it poisons the sort silently")
			}
			if math.IsInf(got, 0) {
				t.Fatalf("Cosine returned %v, must be finite", got)
			}
			if !closeTo(got, c.want) {
				t.Errorf("Cosine = %v, want %v", got, c.want)
			}
		})
	}
}

// TestCosineStaysInRange — the score floors and the distance penalty both
// assume [-1, 1]. Floating-point drift on values that should be exactly 1 is
// real, and a 1.0000000002 would let a pair clear a floor it should not.
func TestCosineStaysInRange(t *testing.T) {
	vectors := [][]float64{
		{1, 1, 1, 1, 1, 1, 1, 1},
		{0.1, 0.2, 0.3},
		{-5, 3, -1},
		{1e8, 1e8},   // large magnitudes
		{1e-8, 1e-8}, // tiny magnitudes
		{0.577350269189626, 0.577350269189626, 0.577350269189626},
	}

	for _, a := range vectors {
		for _, b := range vectors {
			if len(a) != len(b) {
				continue
			}
			got := Cosine(a, b)
			if got < -1 || got > 1 {
				t.Errorf("Cosine(%v, %v) = %v, outside [-1, 1]", a, b, got)
			}
		}
	}
}

// TestCosineIsSymmetric — Score(A,B) must equal Score(B,A), or the greedy
// solver's ordering would depend on which user happened to be iterated first.
func TestCosineIsSymmetric(t *testing.T) {
	a := []float64{0.1, 0.4, -0.2, 0.9}
	b := []float64{0.7, 0.2, 0.5, -0.1}

	if ab, ba := Cosine(a, b), Cosine(b, a); !closeTo(ab, ba) {
		t.Errorf("Cosine(a,b) = %v but Cosine(b,a) = %v", ab, ba)
	}
}

// TestCosineNaNCannotReachSort demonstrates WHY the guard exists, rather than
// asserting it abstractly.
//
// NaN makes every comparison false, so a sort silently produces an arbitrary
// order instead of failing. If Cosine ever returned NaN, greedy would walk a
// garbage-ordered list and pair people close to randomly, with nothing
// erroring anywhere.
func TestCosineNaNCannotReachSort(t *testing.T) {
	// A zero vector is the realistic source: a bad embedding, or a field that
	// was never populated.
	zero := []float64{0, 0, 0}
	normal := []float64{1, 2, 3}

	got := Cosine(zero, normal)
	if math.IsNaN(got) {
		t.Fatal("a zero vector produced NaN")
	}

	// Show the property being defended against: NaN comparisons are all false.
	nan := math.NaN()
	if nan < 1 || nan > 1 || nan == 1 {
		t.Fatal("NaN comparison behaved unexpectedly; the premise of this test is wrong")
	}
	// That is exactly why sort cannot order a slice containing one.
}
