package scoring

import (
	"math"
	"strings"
	"testing"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
)

// The shipped default from .env.example.
const defaultWeights = "music:0.15,books:0.10,cinema:0.10,travel:0.10," +
	"date_idea:0.15,affection:0.15,chat_style:0.25"

func TestParseWeightsAcceptsTheShippedDefault(t *testing.T) {
	w, err := ParseWeights(defaultWeights)
	if err != nil {
		t.Fatalf("the default CATEGORY_WEIGHTS must parse: %v", err)
	}
	if len(w) != 7 {
		t.Errorf("parsed %d categories, want 7", len(w))
	}
	if w["chat_style"] != 0.25 {
		t.Errorf("chat_style = %v, want 0.25", w["chat_style"])
	}
	// Whitespace around entries is normal in a wrapped .env line.
	if _, err := ParseWeights(" music:0.5 , books:0.5 "); err != nil {
		t.Errorf("surrounding whitespace should be tolerated: %v", err)
	}
}

func TestParseWeightsRejects(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantInErr string
	}{
		{"empty", "", "empty"},
		{"only commas", ",,,", "no categories"},
		{"no colon", "music0.5,books0.5", "malformed"},
		{"empty name", ":0.5,books:0.5", "empty category name"},
		{"non-numeric", "music:high,books:0.5", "non-numeric"},
		{"negative weight", "music:-0.5,books:1.5", "negative"},
		{"NaN weight", "music:NaN,books:0.5", "non-finite"},

		// The sum check is what turns a typo'd category name into a visible
		// boot failure instead of a silently dropped category.
		{"sums below 1", "music:0.3,books:0.3", "sums to"},
		{"sums above 1", "music:0.7,books:0.7", "sums to"},

		// Silently keeping the last would change the effective weighting with
		// no signal at all.
		{"duplicate category", "music:0.5,music:0.5", "more than once"},

		// These are INPUTS to chat_style, not categories. Weighting them
		// separately would count chat style twice.
		{"chat_own as a category", "chat_own:0.5,books:0.5", "input to"},
		{"chat_pref as a category", "chat_pref:0.5,books:0.5", "input to"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseWeights(c.in)
			if err == nil {
				t.Fatal("expected an error, got none")
			}
			if !strings.Contains(err.Error(), c.wantInErr) {
				t.Errorf("error %q should mention %q", err, c.wantInErr)
			}
		})
	}
}

// TestScoreWorkedExample reproduces 02_MATCHMAKING_ALGORITHM_DESIGN.md §3.4
// exactly, so the arithmetic is pinned to a number a human checked by hand.
//
// A has music and chat style. B has music, books and chat style.
// Weights: music 0.30, books 0.25, cinema 0.20, travel 0.10, chat_style 0.15.
// Only music and chat_style are shared, so the divisor is 0.45.
func TestScoreWorkedExample(t *testing.T) {
	w, err := ParseWeights("music:0.30,books:0.25,cinema:0.20,travel:0.10,chat_style:0.15")
	if err != nil {
		t.Fatal(err)
	}

	// Identical music vectors give Cosine = 1.0.
	music := []float64{1, 2, 3}

	// Chat style is dual-sided; making all four identical gives S_chat = 1.0.
	chat := []float64{1, 0}

	a := models.Vectors{
		"music":     music,
		"chat_own":  chat,
		"chat_pref": chat,
	}
	b := models.Vectors{
		"music":     music,
		"books":     []float64{5, 5}, // A lacks books, so it drops out
		"chat_own":  chat,
		"chat_pref": chat,
	}

	got, ok := Score(a, b, w)
	if !ok {
		t.Fatal("pair should be scoreable")
	}

	// (0.30*1.0 + 0.15*1.0) / (0.30 + 0.15) = 0.45 / 0.45 = 1.0
	if !closeTo(got, 1.0) {
		t.Errorf("Score = %v, want 1.0", got)
	}

	// The point of the example: books is present for B but not A, so it
	// contributes to NEITHER numerator nor denominator. An incomplete profile
	// is not punished.
}

// TestScoreMissingCategoryDropsOut — the core property of dynamic weight
// normalization.
func TestScoreMissingCategoryDropsOut(t *testing.T) {
	w, err := ParseWeights("music:0.50,books:0.50")
	if err != nil {
		t.Fatal(err)
	}

	same := []float64{1, 1}
	orthogonal := []float64{1, 0}

	// Both share only music, and match perfectly on it.
	a := models.Vectors{"music": same}
	b := models.Vectors{"music": same}

	got, ok := Score(a, b, w)
	if !ok {
		t.Fatal("should be scoreable")
	}
	// Divisor collapses to 0.50 and music normalizes up to 100%.
	if !closeTo(got, 1.0) {
		t.Errorf("Score = %v, want 1.0 — the missing category must not drag it down", got)
	}

	// A nil value means "no data", the same as an absent key.
	c := models.Vectors{"music": same, "books": nil}
	if got, ok := Score(a, c, w); !ok || !closeTo(got, 1.0) {
		t.Errorf("Score = %v (ok=%v) with a nil vector, want 1.0 — nil is absence", got, ok)
	}

	// An EMPTY slice is absence too.
	d := models.Vectors{"music": same, "books": []float64{}}
	if got, ok := Score(a, d, w); !ok || !closeTo(got, 1.0) {
		t.Errorf("Score = %v (ok=%v) with an empty vector, want 1.0", got, ok)
	}

	_ = orthogonal
}

// TestScoreOrthogonalIsWorseThanMissing is the rule that was only in the
// superseded Gen 2 doc until it was folded into 04 §6.2.
//
// If both users HAVE data for a category but the vectors are orthogonal, the
// weight stays in the denominator. So "compared and found nothing in common"
// must score strictly worse than "never compared". Easy to implement by
// accident as a drop-out.
func TestScoreOrthogonalIsWorseThanMissing(t *testing.T) {
	w, err := ParseWeights("music:0.50,books:0.50")
	if err != nil {
		t.Fatal(err)
	}

	same := []float64{1, 1}
	orthogonal := []float64{1, 0}
	orthogonalOther := []float64{0, 1}

	// Case 1: music matches, books absent for both. Divisor 0.50.
	missing := models.Vectors{"music": same}
	scoreMissing, ok := Score(missing, models.Vectors{"music": same}, w)
	if !ok {
		t.Fatal("should be scoreable")
	}

	// Case 2: music matches, books present for both but orthogonal.
	// Divisor 1.00, numerator only 0.50.
	sharedA := models.Vectors{"music": same, "books": orthogonal}
	sharedB := models.Vectors{"music": same, "books": orthogonalOther}
	scoreOrthogonal, ok := Score(sharedA, sharedB, w)
	if !ok {
		t.Fatal("should be scoreable")
	}

	if !closeTo(scoreMissing, 1.0) {
		t.Errorf("missing-category score = %v, want 1.0", scoreMissing)
	}
	if !closeTo(scoreOrthogonal, 0.5) {
		t.Errorf("orthogonal-category score = %v, want 0.5", scoreOrthogonal)
	}
	if scoreOrthogonal >= scoreMissing {
		t.Errorf("orthogonal (%v) must score WORSE than missing (%v): "+
			"'compared and found nothing in common' is a stronger negative "+
			"than 'never compared'", scoreOrthogonal, scoreMissing)
	}
}

// TestScoreUnscoreablePairs — no shared categories means the denominator is 0
// and the score is undefined. Must be INELIGIBLE, never zero.
func TestScoreUnscoreablePairs(t *testing.T) {
	w, err := ParseWeights("music:0.50,books:0.50")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		a, b models.Vectors
	}{
		{"both empty", models.Vectors{}, models.Vectors{}},
		{"both nil", nil, nil},
		{"disjoint categories",
			models.Vectors{"music": {1, 1}},
			models.Vectors{"books": {1, 1}}},
		{"only categories outside the weights map",
			models.Vectors{"astrology": {1, 1}},
			models.Vectors{"astrology": {1, 1}}},
		{"all values nil",
			models.Vectors{"music": nil, "books": nil},
			models.Vectors{"music": nil, "books": nil}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := Score(c.a, c.b, w)
			if ok {
				t.Errorf("pair reported scoreable with score %v; no shared data "+
					"means UNSCOREABLE, not a bad match", got)
			}
			if got != 0 {
				t.Errorf("unscoreable pair returned %v, want 0", got)
			}
		})
	}
}

// TestScoreChatStyleIsDualSided — not "how similar are our styles" but "how
// well does my style fit what you have preferred, and vice versa".
func TestScoreChatStyleIsDualSided(t *testing.T) {
	w, err := ParseWeights("chat_style:1.0")
	if err != nil {
		t.Fatal(err)
	}

	// A's style is exactly what B prefers, but B's style is orthogonal to what
	// A prefers. One direction perfect, the other zero -> S_chat = 0.5.
	a := models.Vectors{
		"chat_own":  {1, 0},
		"chat_pref": {1, 0},
	}
	b := models.Vectors{
		"chat_own":  {0, 1}, // orthogonal to a.chat_pref
		"chat_pref": {1, 0}, // matches a.chat_own
	}

	got, ok := Score(a, b, w)
	if !ok {
		t.Fatal("should be scoreable")
	}
	if !closeTo(got, 0.5) {
		t.Errorf("Score = %v, want 0.5 — one direction fits, the other does not", got)
	}

	// Symmetry: swapping the users must give the same answer, or greedy's
	// ordering would depend on iteration order.
	swapped, _ := Score(b, a, w)
	if !closeTo(got, swapped) {
		t.Errorf("Score(a,b) = %v but Score(b,a) = %v", got, swapped)
	}
}

// TestScoreChatStyleNeedsAllFour documents the interpretation chosen for
// I_chat: the category's data is the (own, pref) PAIR, from both users.
//
// Consequence: chat_pref only exists after a user has ACCEPTED someone
// post-reveal, so most users have chat_own long before chat_pref and this
// category — the most heavily weighted — drops out for them. The remaining
// categories renormalize, which is the intended behaviour.
func TestScoreChatStyleNeedsAllFour(t *testing.T) {
	w, err := ParseWeights("music:0.50,chat_style:0.50")
	if err != nil {
		t.Fatal(err)
	}

	vec := []float64{1, 0}
	complete := models.Vectors{"music": vec, "chat_own": vec, "chat_pref": vec}

	partials := map[string]models.Vectors{
		"no chat data at all": {"music": vec},
		"chat_own only":       {"music": vec, "chat_own": vec},
		"chat_pref only":      {"music": vec, "chat_pref": vec},
		"chat_own is nil":     {"music": vec, "chat_own": nil, "chat_pref": vec},
		"chat_pref is empty":  {"music": vec, "chat_own": vec, "chat_pref": []float64{}},
	}

	for name, partial := range partials {
		t.Run(name, func(t *testing.T) {
			got, ok := Score(complete, partial, w)
			if !ok {
				t.Fatal("music is shared, so the pair is still scoreable")
			}
			// chat_style drops out; music renormalizes to 100% and matches.
			if !closeTo(got, 1.0) {
				t.Errorf("Score = %v, want 1.0 — chat_style should have dropped "+
					"out entirely rather than contributing a partial signal", got)
			}
		})
	}
}

// TestScoreStaysInRange — the floors in 04 §7 compare against this, so a value
// outside [-1, 1] would let a pair clear a floor it should not.
func TestScoreStaysInRange(t *testing.T) {
	w, err := ParseWeights(defaultWeights)
	if err != nil {
		t.Fatal(err)
	}

	vectors := [][]float64{{1, 1}, {1, -1}, {-1, -1}, {0.5, 0.25}}

	for _, va := range vectors {
		for _, vb := range vectors {
			a := models.Vectors{"music": va, "books": va, "chat_own": va, "chat_pref": va}
			b := models.Vectors{"music": vb, "books": vb, "chat_own": vb, "chat_pref": vb}

			got, ok := Score(a, b, w)
			if !ok {
				continue
			}
			if math.IsNaN(got) {
				t.Fatalf("Score returned NaN for %v vs %v", va, vb)
			}
			if got < -1 || got > 1 {
				t.Errorf("Score(%v, %v) = %v, outside [-1, 1]", va, vb, got)
			}
		}
	}
}
