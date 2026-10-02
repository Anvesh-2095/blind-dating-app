package scoring

import (
	"sort"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
)

// Candidate is one user under consideration for a given centre hex.
type Candidate struct {
	Payload *models.QueuePayload

	// Ring is the grid distance from the CENTRE hex, 0..MaxK. It must survive
	// the gather step (04 §5 step 2): the distance penalty is indexed by it,
	// so flattening the rings into one list applies the wrong penalty to every
	// candidate — silently.
	Ring int

	// K is how far THIS user has earned the right to search, derived from
	// their own wait time. Not the same as Ring: Ring is where they are, K is
	// how far they have agreed to look.
	K int
}

// Pair is a proposed match.
type Pair struct {
	A, B *models.QueuePayload

	// RawScore travels alongside EffectiveScore all the way to Kafka. Tuning
	// the distance penalty later is impossible without the unpenalised value:
	// if k=1 and k=2 matches rarely form the penalty is too steep, and if they
	// form as often as k=0 it is too shallow — neither is answerable from the
	// effective score alone (04 §12).
	RawScore       float64
	EffectiveScore float64

	// Ring is the grid distance between A and B.
	Ring int
}

// prepared caches per-candidate work that would otherwise be redone for every
// pair. At 500 candidates that is 500 allocations instead of 250k lookups.
type prepared struct {
	Candidate
	seen map[string]struct{}
}

// Solve builds eligible pairs, prices them by distance, and assigns greedily
// (04 §6.4).
//
// centre holds users whose home hex IS the hex being processed; ring holds
// users pulled in from surrounding hexes.
//
// INVARIANT 11 — centre hex owns the claim. Pairs are only formed between two
// centre users, or a centre user and a ring user. Never ring-to-ring: those two
// belong to somebody else's centre, and pairing them here would mean the same
// pair is evaluated from three different centres instead of one.
//
// Greedy descending rather than Hungarian: true maximum-weight bipartite
// matching is O(N³), roughly 10⁹ operations at N=1000, which does not fit a 15s
// tick across many hexes. Greedy is O(N² log N) and typically within 5–10% of
// optimal (04 §6.4).
func Solve(centre, ring []Candidate, w Weights, penalties []float64, floor float64) []Pair {
	centres := prepare(centre)
	rings := prepare(ring)

	// Build every eligible pair first, then sort, then assign. Greedy needs to
	// see the whole sorted list — taking the first pair above a threshold as
	// it is found strands people: A–B at 0.72 forms while C is left with a 0.4
	// partner, when A–C 0.68 plus B–D 0.71 was available and better for
	// everyone (04 §1, change 5).
	var pairs []Pair

	// centre x centre. Start j at i+1 so each unordered pair is considered once.
	for i := 0; i < len(centres); i++ {
		for j := i + 1; j < len(centres); j++ {
			if p, ok := evaluate(centres[i], centres[j], 0, w, penalties, floor); ok {
				pairs = append(pairs, p)
			}
		}
	}

	// centre x ring. Grid distance IS the ring index: the centre user's home
	// hex is the centre, so a candidate found in ring k is exactly k away.
	// That is why gather must preserve the ring — it saves a GridDistance call
	// per pair, and GridDistance is cgo.
	for i := range centres {
		for j := range rings {
			if p, ok := evaluate(centres[i], rings[j], rings[j].Ring, w, penalties, floor); ok {
				pairs = append(pairs, p)
			}
		}
	}

	// SliceStable, not Slice. Candidates arrive oldest-first from ZRANGE, so a
	// stable sort makes ties resolve in favour of whoever has waited longer —
	// fairness for free — and makes the output deterministic, which an
	// unstable sort would not.
	sort.SliceStable(pairs, func(i, j int) bool {
		return pairs[i].EffectiveScore > pairs[j].EffectiveScore
	})

	// Walk the sorted list, taking any pair whose members are both still free.
	claimed := make(map[string]struct{}, len(centres)+len(rings))
	matches := make([]Pair, 0, len(centres)/2)

	for _, p := range pairs {
		if _, taken := claimed[p.A.UserID]; taken {
			continue
		}
		if _, taken := claimed[p.B.UserID]; taken {
			continue
		}
		claimed[p.A.UserID] = struct{}{}
		claimed[p.B.UserID] = struct{}{}
		matches = append(matches, p)
	}
	return matches
}

// evaluate applies the hard filters and the score floor to one pair.
func evaluate(a, b prepared, ring int, w Weights, penalties []float64, floor float64) (Pair, bool) {
	if !eligible(a, b, ring) {
		return Pair{}, false
	}

	raw, scoreable := Score(a.Payload.Vectors, b.Payload.Vectors, w)
	if !scoreable {
		// No shared categories at all. UNSCOREABLE, not a bad match — dropped
		// exactly like a hard-filter failure (04 §6.2).
		return Pair{}, false
	}

	effective := Effective(raw, ring, penalties)
	if effective < floor {
		return Pair{}, false
	}

	return Pair{
		A:              a.Payload,
		B:              b.Payload,
		RawScore:       raw,
		EffectiveScore: effective,
		Ring:           ring,
	}, true
}

// eligible applies the hard filters (04 §6.1) plus the symmetry rule.
//
// Cheap boolean checks first: there is no reason to spend seven cosine
// similarities on a pair that is disqualified anyway.
func eligible(a, b prepared, ring int) bool {
	pa, pb := a.Payload, b.Payload

	if pa.UserID == pb.UserID {
		return false
	}

	// SYMMETRY RULE (04 §7). A pair may form only if BOTH users' current k
	// covers the distance between them. Otherwise an impatient user at k=2
	// gets matched to someone 6 km away who has waited ten seconds and has not
	// agreed to that reach.
	//
	// Independent of the distance penalty: this gates ELIGIBILITY, the penalty
	// PRICES it.
	if ring > a.K || ring > b.K {
		return false
	}

	// Mutual gender/target compatibility.
	if pa.Gender != pb.Target || pb.Gender != pa.Target {
		return false
	}

	// Mutual age range — each must fall inside the other's stated bounds.
	if pa.Age < pb.AgeMin || pa.Age > pb.AgeMax {
		return false
	}
	if pb.Age < pa.AgeMin || pb.Age > pa.AgeMax {
		return false
	}

	// Recently paired, in either direction. The list is carried in the payload
	// precisely so this costs a set lookup rather than a database round trip
	// (04 §3.3).
	if _, seen := a.seen[pb.UserID]; seen {
		return false
	}
	if _, seen := b.seen[pa.UserID]; seen {
		return false
	}

	return true
}

// prepare turns each candidate's seen slice into a set, once.
//
// The list holds up to 50 entries. Scanning it per pair would be 250k x 50
// string comparisons per hex; building the sets up front makes it 500
// allocations and O(1) lookups.
func prepare(candidates []Candidate) []prepared {
	out := make([]prepared, 0, len(candidates))
	for _, c := range candidates {
		if c.Payload == nil {
			// A nil payload would panic in eligible(). Gather skips missing
			// MGET entries, so this should be unreachable — but a panic in a
			// worker takes the whole engine down.
			continue
		}
		seen := make(map[string]struct{}, len(c.Payload.Seen))
		for _, id := range c.Payload.Seen {
			seen[id] = struct{}{}
		}
		out = append(out, prepared{Candidate: c, seen: seen})
	}
	return out
}
