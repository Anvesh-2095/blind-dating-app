package scoring

import (
	"math"
	"testing"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
)

// The shipped ladder values from 04 §6.3.
var testPenalties = []float64{0.00, 0.05, 0.10}

func TestEffective(t *testing.T) {
	cases := []struct {
		name string
		raw  float64
		ring int
		want float64
	}{
		{"same hex costs nothing", 0.70, 0, 0.70},
		{"adjacent ring costs 0.05", 0.70, 1, 0.65},
		{"two rings costs 0.10", 0.70, 2, 0.60},

		// Config validates len(DISTANCE_PENALTY) == MAX_K+1, so these should
		// be unreachable. Indexing out of bounds panics, and a panic in a
		// worker takes the whole engine down rather than failing one hex.
		{"ring above the table clamps", 0.70, 99, 0.60},
		{"negative ring clamps", 0.70, -1, 0.70},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Effective(c.raw, c.ring, testPenalties); !closeTo(got, c.want) {
				t.Errorf("Effective(%v, %d) = %v, want %v", c.raw, c.ring, got, c.want)
			}
		})
	}

	if got := Effective(0.70, 1, nil); !closeTo(got, 0.70) {
		t.Errorf("with no penalty table, Effective should be a no-op, got %v", got)
	}
}

// --- helpers for building candidates ---

type userOpt func(*models.QueuePayload)

func withSeen(ids ...string) userOpt {
	return func(p *models.QueuePayload) { p.Seen = ids }
}
func withGender(gender, target string) userOpt {
	return func(p *models.QueuePayload) { p.Gender, p.Target = gender, target }
}
func withAge(age, min, max int) userOpt {
	return func(p *models.QueuePayload) { p.Age, p.AgeMin, p.AgeMax = age, min, max }
}
func withVectors(v models.Vectors) userOpt {
	return func(p *models.QueuePayload) { p.Vectors = v }
}

// user builds a payload that passes every hard filter by default, so each test
// only has to express the one thing it is actually about.
func user(id string, opts ...userOpt) *models.QueuePayload {
	p := &models.QueuePayload{
		UserID: id,
		Gender: "M", Target: "F",
		Age: 25, AgeMin: 18, AgeMax: 99,
		Vectors: models.Vectors{"music": {1, 0}},
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// vectorScoring returns vectors whose cosine against {1,0} is exactly target,
// letting a test dial in a precise raw score.
//
// cos({1,0}, {t, sqrt(1-t²)}) = t / 1 = t.
func vectorScoring(target float64) models.Vectors {
	y := 0.0
	if rem := 1 - target*target; rem > 0 {
		y = math.Sqrt(rem)
	}
	return models.Vectors{"music": {target, y}}
}

// THE ACCEPTANCE TEST FOR T11 (04 §6.3).
//
// At attempt 3, floor 0.60:
//
//	X  k=1  raw 0.70  effective 0.65  -> passes
//	Y  k=0  raw 0.62  effective 0.62  -> passes
//	Z  k=1  raw 0.63  effective 0.58  -> FAILS the floor
//
// Greedy takes X: better even after paying the distance cost. Z looked
// acceptable on raw score but is not worth 3 km.
//
// This one test proves the penalty and the floor interact correctly, and that
// the penalty reorders rather than merely truncating — Z beats Y on RAW score
// yet loses on effective.
func TestSolveWorkedExampleFromSpec(t *testing.T) {
	w, err := ParseWeights("music:1.0")
	if err != nil {
		t.Fatal(err)
	}

	// The centre user everyone is being compared against.
	me := Candidate{Payload: user("me", withVectors(models.Vectors{"music": {1, 0}}),
		withGender("F", "M")), Ring: 0, K: 2}

	x := Candidate{Payload: user("X", withVectors(vectorScoring(0.70))), Ring: 1, K: 2}
	y := Candidate{Payload: user("Y", withVectors(vectorScoring(0.62))), Ring: 0, K: 2}
	z := Candidate{Payload: user("Z", withVectors(vectorScoring(0.63))), Ring: 1, K: 2}

	// Y is in the centre hex; X and Z were pulled in from ring 1.
	matches := Solve(
		[]Candidate{me, y},
		[]Candidate{x, z},
		w, testPenalties, 0.60,
	)

	if len(matches) != 1 {
		t.Fatalf("got %d matches, want exactly 1", len(matches))
	}

	got := matches[0]
	partner := got.B.UserID
	if got.A.UserID != "me" {
		partner = got.A.UserID
	}

	if partner != "X" {
		t.Errorf("greedy paired with %s, want X — X is better even after paying "+
			"the distance cost", partner)
	}
	if !closeTo(got.RawScore, 0.70) {
		t.Errorf("raw score = %v, want 0.70", got.RawScore)
	}
	if !closeTo(got.EffectiveScore, 0.65) {
		t.Errorf("effective score = %v, want 0.65", got.EffectiveScore)
	}
	if got.Ring != 1 {
		t.Errorf("ring = %d, want 1", got.Ring)
	}
}

// TestSolveZIsExcludedByTheFloor isolates the half of the example that is easy
// to lose: Z beats Y on RAW score but loses on EFFECTIVE, which a floor alone
// could never express.
func TestSolveZIsExcludedByTheFloor(t *testing.T) {
	w, _ := ParseWeights("music:1.0")

	me := Candidate{Payload: user("me", withVectors(models.Vectors{"music": {1, 0}}),
		withGender("F", "M")), Ring: 0, K: 2}
	z := Candidate{Payload: user("Z", withVectors(vectorScoring(0.63))), Ring: 1, K: 2}

	// Z alone, at the attempt-3 floor: 0.63 raw - 0.05 = 0.58 < 0.60.
	matches := Solve([]Candidate{me}, []Candidate{z}, w, testPenalties, 0.60)
	if len(matches) != 0 {
		t.Errorf("Z should fail the floor at 0.58 effective, got %d matches", len(matches))
	}

	// Same pair at the attempt-4 floor (0.50) does form — floors decay, so
	// nothing that qualified stays disqualified forever.
	matches = Solve([]Candidate{me}, []Candidate{z}, w, testPenalties, 0.50)
	if len(matches) != 1 {
		t.Errorf("Z should qualify once the floor decays to 0.50, got %d", len(matches))
	}
}

// TestSolveSymmetryRule (04 §7) — a pair forms only if BOTH users' k covers the
// distance. Otherwise an impatient user at k=2 gets matched to someone 6 km
// away who has waited ten seconds and never agreed to that reach.
func TestSolveSymmetryRule(t *testing.T) {
	w, _ := ParseWeights("music:1.0")
	perfect := models.Vectors{"music": {1, 0}}

	cases := []struct {
		name      string
		centreK   int
		ringK     int
		ring      int
		wantMatch bool
	}{
		{"both cover distance 1", 1, 1, 1, true},
		{"both cover distance 2", 2, 2, 2, true},
		{"same hex needs no reach", 0, 0, 0, true},

		{"patient centre, fresh ring user", 2, 0, 2, false},
		{"fresh centre, patient ring user", 0, 2, 2, false},
		{"both patient but not enough", 1, 1, 2, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			me := Candidate{
				Payload: user("me", withVectors(perfect), withGender("F", "M")),
				Ring:    0, K: c.centreK,
			}
			other := Candidate{
				Payload: user("other", withVectors(perfect)),
				Ring:    c.ring, K: c.ringK,
			}

			matches := Solve([]Candidate{me}, []Candidate{other}, w, testPenalties, 0.0)
			if got := len(matches) == 1; got != c.wantMatch {
				t.Errorf("match=%v, want %v (ring %d, centre k=%d, other k=%d)",
					got, c.wantMatch, c.ring, c.centreK, c.ringK)
			}
		})
	}
}

// TestSolveHardFilters (04 §6.1).
func TestSolveHardFilters(t *testing.T) {
	w, _ := ParseWeights("music:1.0")
	perfect := models.Vectors{"music": {1, 0}}

	cases := []struct {
		name      string
		a, b      *models.QueuePayload
		wantMatch bool
	}{
		{
			"compatible",
			user("a", withVectors(perfect), withGender("F", "M"), withAge(25, 18, 99)),
			user("b", withVectors(perfect), withGender("M", "F"), withAge(25, 18, 99)),
			true,
		},
		{
			"gender/target not mutual",
			user("a", withVectors(perfect), withGender("F", "M")),
			user("b", withVectors(perfect), withGender("F", "M")),
			false,
		},
		{
			"a is outside b's age range",
			user("a", withVectors(perfect), withGender("F", "M"), withAge(45, 18, 99)),
			user("b", withVectors(perfect), withGender("M", "F"), withAge(25, 18, 30)),
			false,
		},
		{
			"b is outside a's age range",
			user("a", withVectors(perfect), withGender("F", "M"), withAge(25, 18, 30)),
			user("b", withVectors(perfect), withGender("M", "F"), withAge(45, 18, 99)),
			false,
		},
		{
			"a has seen b",
			user("a", withVectors(perfect), withGender("F", "M"), withSeen("b")),
			user("b", withVectors(perfect), withGender("M", "F")),
			false,
		},
		{
			"b has seen a — either direction blocks",
			user("a", withVectors(perfect), withGender("F", "M")),
			user("b", withVectors(perfect), withGender("M", "F"), withSeen("a")),
			false,
		},
		{
			"no shared categories is UNSCOREABLE, not a bad match",
			user("a", withVectors(models.Vectors{"music": {1, 0}}), withGender("F", "M")),
			user("b", withVectors(models.Vectors{"books": {1, 0}}), withGender("M", "F")),
			false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			matches := Solve(
				[]Candidate{
					{Payload: c.a, Ring: 0, K: 2},
					{Payload: c.b, Ring: 0, K: 2},
				},
				nil, w, testPenalties, 0.0,
			)
			if got := len(matches) == 1; got != c.wantMatch {
				t.Errorf("match=%v, want %v", got, c.wantMatch)
			}
		})
	}
}

// TestSolveGreedyTakesBestFirstAndClaimsExclusively — the core of the solver.
// Each user appears in at most one pair, and the highest effective score wins.
func TestSolveGreedyTakesBestFirstAndClaimsExclusively(t *testing.T) {
	w, _ := ParseWeights("music:1.0")

	// Two women, two men. a1 matches b1 perfectly and b2 weakly; a2 matches
	// both moderately. Greedy should take the 1.0 pair first, leaving a2-b2.
	a1 := Candidate{Payload: user("a1", withGender("F", "M"),
		withVectors(models.Vectors{"music": {1, 0}})), K: 2}
	a2 := Candidate{Payload: user("a2", withGender("F", "M"),
		withVectors(vectorScoring(0.8))), K: 2}
	b1 := Candidate{Payload: user("b1", withGender("M", "F"),
		withVectors(models.Vectors{"music": {1, 0}})), K: 2}
	b2 := Candidate{Payload: user("b2", withGender("M", "F"),
		withVectors(vectorScoring(0.5))), K: 2}

	matches := Solve([]Candidate{a1, a2, b1, b2}, nil, w, testPenalties, 0.0)

	if len(matches) != 2 {
		t.Fatalf("got %d matches, want 2 (everyone paired)", len(matches))
	}

	// Highest effective score comes first.
	if matches[0].EffectiveScore < matches[1].EffectiveScore {
		t.Error("matches are not in descending effective-score order")
	}

	// Nobody appears twice.
	seen := map[string]int{}
	for _, m := range matches {
		seen[m.A.UserID]++
		seen[m.B.UserID]++
	}
	for id, count := range seen {
		if count != 1 {
			t.Errorf("user %s appears in %d pairs, want 1", id, count)
		}
	}

	// The best available pair must be the one taken first.
	if !closeTo(matches[0].EffectiveScore, 1.0) {
		t.Errorf("best match scored %v, want the perfect 1.0 pair first",
			matches[0].EffectiveScore)
	}
}

// TestSolveNeverPairsRingToRing — INVARIANT 11.
//
// Two ring users belong to somebody else's centre. Pairing them here would
// mean the same pair is evaluated from three different centres rather than one.
func TestSolveNeverPairsRingToRing(t *testing.T) {
	w, _ := ParseWeights("music:1.0")
	perfect := models.Vectors{"music": {1, 0}}

	r1 := Candidate{Payload: user("r1", withGender("F", "M"), withVectors(perfect)), Ring: 1, K: 2}
	r2 := Candidate{Payload: user("r2", withGender("M", "F"), withVectors(perfect)), Ring: 1, K: 2}

	// No centre users at all: nothing can form.
	if matches := Solve(nil, []Candidate{r1, r2}, w, testPenalties, 0.0); len(matches) != 0 {
		t.Errorf("got %d matches from ring-only candidates, want 0 — "+
			"ring users are candidates, never claimants", len(matches))
	}
}

// TestSolveIsDeterministic — an unstable sort would make the same input
// produce different pairings run to run, which would be miserable to debug and
// would break the integration tests in T14.
func TestSolveIsDeterministic(t *testing.T) {
	w, _ := ParseWeights("music:1.0")
	perfect := models.Vectors{"music": {1, 0}}

	build := func() []Candidate {
		var centre []Candidate
		for _, id := range []string{"f1", "f2", "f3"} {
			centre = append(centre, Candidate{
				Payload: user(id, withGender("F", "M"), withVectors(perfect)),
				Ring:    0, K: 2,
			})
		}
		for _, id := range []string{"m1", "m2", "m3"} {
			centre = append(centre, Candidate{
				Payload: user(id, withGender("M", "F"), withVectors(perfect)),
				Ring:    0, K: 2,
			})
		}
		return centre
	}

	firstMatches := Solve(build(), nil, w, testPenalties, 0.0)
	for i := 0; i < 20; i++ {
		again := Solve(build(), nil, w, testPenalties, 0.0)
		if len(again) != len(firstMatches) {
			t.Fatalf("run %d produced %d matches, first run produced %d",
				i, len(again), len(firstMatches))
		}
		for j := range again {
			if again[j].A.UserID != firstMatches[j].A.UserID ||
				again[j].B.UserID != firstMatches[j].B.UserID {
				t.Fatalf("run %d pair %d = (%s,%s), first run = (%s,%s)",
					i, j, again[j].A.UserID, again[j].B.UserID,
					firstMatches[j].A.UserID, firstMatches[j].B.UserID)
			}
		}
	}
}

// TestSolveHandlesEmptyAndNil — a hex can empty between the ZRANGE and the
// MGET, and gather skips missing payloads.
func TestSolveHandlesDegenerateInput(t *testing.T) {
	w, _ := ParseWeights("music:1.0")

	if got := Solve(nil, nil, w, testPenalties, 0.0); len(got) != 0 {
		t.Errorf("nil input produced %d matches", len(got))
	}
	if got := Solve([]Candidate{}, []Candidate{}, w, testPenalties, 0.0); len(got) != 0 {
		t.Errorf("empty input produced %d matches", len(got))
	}

	// A nil payload would panic in eligible(); it must be skipped instead.
	withNil := []Candidate{
		{Payload: nil, Ring: 0, K: 2},
		{Payload: user("real", withGender("F", "M")), Ring: 0, K: 2},
	}
	if got := Solve(withNil, nil, w, testPenalties, 0.0); len(got) != 0 {
		t.Errorf("nil payload produced %d matches", len(got))
	}

	// A single user cannot pair with anyone.
	solo := []Candidate{{Payload: user("solo"), Ring: 0, K: 2}}
	if got := Solve(solo, nil, w, testPenalties, 0.0); len(got) != 0 {
		t.Errorf("a lone user produced %d matches", len(got))
	}
}
