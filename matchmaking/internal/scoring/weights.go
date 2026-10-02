package scoring

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
)

// Category keys with special meaning.
//
// CategoryChatStyle is ONE weight that reads TWO vectors from EACH user, so
// chat_own and chat_pref must never appear in the weights map themselves —
// they are not categories, they are the inputs to this one.
const (
	CategoryChatStyle = "chat_style"
	VectorChatOwn     = "chat_own"
	VectorChatPref    = "chat_pref"
)

// weightSumTolerance allows for float accumulation when parsing. Seven
// three-decimal values will not sum to exactly 1.0 in binary floating point.
const weightSumTolerance = 1e-6

// Weights maps a category name to its base weight w_k. Sums to 1.0.
//
// THIS IS THE AUTHORITY on which categories count (04 §3.3) — not the payload.
// A category in a user's vectors but absent here is ignored; a category here
// but absent from a user's vectors is missing data, exactly I_k = 0. That is
// what lets a new category be added with no code change in either binary.
type Weights map[string]float64

// ParseWeights reads the CATEGORY_WEIGHTS config string.
//
//	music:0.15,books:0.10,cinema:0.10,travel:0.10,date_idea:0.15,affection:0.15,chat_style:0.25
//
// Validated at boot rather than trusted, because this string is the ONLY place
// a mistyped category name can enter the system — no Go code anywhere types
// one. A typo here silently drops that category from every comparison, so the
// sum check is what turns it into a visible boot failure instead.
func ParseWeights(s string) (Weights, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("CATEGORY_WEIGHTS is empty")
	}

	w := make(Weights)
	for _, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		name, value, found := strings.Cut(entry, ":")
		if !found {
			return nil, fmt.Errorf("malformed entry %q, want name:weight", entry)
		}

		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("entry %q has an empty category name", entry)
		}
		if _, dup := w[name]; dup {
			// Silently keeping the last would change the effective weighting
			// with no signal at all.
			return nil, fmt.Errorf("category %q appears more than once", name)
		}
		if name == VectorChatOwn || name == VectorChatPref {
			// These are the INPUTS to chat_style, not categories. Weighting
			// them separately would count chat style twice and break the
			// sum-to-1.0 meaning.
			return nil, fmt.Errorf(
				"%q is an input to %q, not a category of its own — remove it",
				name, CategoryChatStyle)
		}

		weight, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return nil, fmt.Errorf("category %q has a non-numeric weight %q", name, value)
		}
		if math.IsNaN(weight) || math.IsInf(weight, 0) {
			return nil, fmt.Errorf("category %q has a non-finite weight", name)
		}
		if weight < 0 {
			// A negative weight would mean "being similar here makes you a
			// worse match", which is not a thing this design expresses.
			return nil, fmt.Errorf("category %q has a negative weight %v", name, weight)
		}
		w[name] = weight
	}

	if len(w) == 0 {
		return nil, fmt.Errorf("CATEGORY_WEIGHTS parsed to no categories")
	}

	var sum float64
	for _, weight := range w {
		sum += weight
	}
	if math.Abs(sum-1.0) > weightSumTolerance {
		return nil, fmt.Errorf("CATEGORY_WEIGHTS sums to %v, must be 1.0", sum)
	}
	return w, nil
}

// Score computes the dynamic-weight-normalized similarity of two users
// (04 §6.2).
//
//	              Σ  I_k · w_k · Cosine(V_k^A, V_k^B)
//	Score(A,B) = ─────────────────────────────────────
//	              Σ  I_k · w_k
//
// I_k = 1 iff BOTH users have usable data for category k. A category neither
// filled in drops out of numerator AND denominator, so an incomplete profile
// is not punished — the remaining categories renormalize to 100%.
//
// The bool is false when the pair is UNSCOREABLE: no shared categories at all,
// so the denominator is 0. Treat that as ineligible, exactly like a hard-filter
// failure — NOT as a score of zero. "We have nothing to compare" is a different
// claim from "we compared and found nothing in common", and conflating them
// would let two empty profiles look like a mediocre match.
func Score(a, b models.Vectors, w Weights) (float64, bool) {
	var numerator, denominator float64

	for category, weight := range w {
		var sim float64
		var shared bool

		if category == CategoryChatStyle {
			sim, shared = chatStyleSimilarity(a, b)
		} else {
			shared = a.Has(category) && b.Has(category)
			if shared {
				sim = Cosine(a[category], b[category])
			}
		}

		if !shared {
			continue
		}

		// ORTHOGONAL IS NOT THE SAME AS MISSING (04 §6.2). Both users have
		// data here, so the weight stays in the denominator even when the
		// similarity is 0. "Compared and found nothing in common" therefore
		// scores strictly WORSE than "never compared" — which is correct, and
		// is why this adds to the denominator outside any check on sim.
		numerator += weight * sim
		denominator += weight
	}

	if denominator == 0 {
		return 0, false
	}
	return numerator / denominator, true
}

// chatStyleSimilarity is the dual-sided chat-style term (04 §6.2).
//
//	S_chat = ½ [ Cosine(chat_own^A, chat_pref^B) + Cosine(chat_own^B, chat_pref^A) ]
//
// Not "how similar are our styles" but "how well does my style fit what you
// have historically preferred, and vice versa" — which is why it is averaged
// across both directions rather than computed once.
//
// REQUIRES ALL FOUR VECTORS. The spec says I_k = 1 iff both users have data for
// the category, and for this category the data is the (own, pref) pair. Scoring
// on only one available direction would measure whether A suits B without
// whether B suits A — a different and weaker signal, not a halved one.
//
// Consequence worth knowing: chat_pref is a rolling average of partners a user
// has ACCEPTED post-reveal (05_PROFILE_AND_MODERATION.md §1.3), so most users
// have chat_own long before chat_pref. This category — the most heavily
// weighted — therefore drops out for them entirely, and the others renormalize
// up. That is the intended behaviour: we genuinely do not know their preference
// yet, and a guess averaged in would be worse than an honest absence.
func chatStyleSimilarity(a, b models.Vectors) (float64, bool) {
	if !a.Has(VectorChatOwn) || !a.Has(VectorChatPref) ||
		!b.Has(VectorChatOwn) || !b.Has(VectorChatPref) {
		return 0, false
	}

	aFitsB := Cosine(a[VectorChatOwn], b[VectorChatPref])
	bFitsA := Cosine(b[VectorChatOwn], a[VectorChatPref])
	return (aFitsB + bFitsA) / 2, true
}
