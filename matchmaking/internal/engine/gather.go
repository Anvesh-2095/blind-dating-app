// Package engine is the Matching Engine: lease a hex, score its pairs, claim,
// commit.
//
// Stateless and interchangeable. Work is leased rather than assigned, so a dead
// worker's hex is picked up by another on the next tick — no leader election,
// no region pinning, no manual rebalancing on deploy (04 §5).
package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/models"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/scoring"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/spatial"
	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/store"
)

// GatherParams groups what Gather needs to read one hex and its rings.
//
// A struct rather than eight positional parameters: the four ints and two
// durations would otherwise be trivially transposable at the call site, and
// swapping maxK with attemptsPerK compiles cleanly and silently produces the
// wrong ladder.
type GatherParams struct {
	Hex string

	// MaxK is how many rings out to read. Cells grow as 3k²+3k+1, so k=2 is
	// 19 cells and k=3 would be 37.
	MaxK int

	// AttemptsPerK and Tick derive each candidate's own K from their wait.
	AttemptsPerK int
	Tick         time.Duration

	// Cap is batch_cap_per_side: the oldest N per cell (04 §5 step 3). The
	// ZSET score gives fairness for free — anyone deferred past the cap is by
	// definition newer than everyone processed.
	Cap int64

	// Now must come from Redis TIME, never a worker clock (invariant 1).
	Now int64
}

// Gather reads the centre hex and its k-rings into scored-ready candidates
// (04 §5 step 2).
//
// Returns centre candidates and ring candidates SEPARATELY. That split is
// invariant 11: only users whose home hex is the centre may be claimed here.
// Ring users are candidates but never claimants, so every user is owned by
// exactly one centre.
//
// Reads are non-atomic and may be slightly stale. That is deliberate and
// costs a wasted comparison, not correctness — a user already claimed by
// another worker simply fails the claim in commit and is skipped. Making the
// READ atomic across hexes is impossible under Redis Cluster (cross-slot) and
// unnecessary; making the CLAIM atomic is trivial and sufficient (04 §5 step 7).
func Gather(
	ctx context.Context,
	st *store.Store,
	ix *spatial.Indexer,
	p GatherParams,
) (centre, ring []scoring.Candidate, err error) {
	// Rings returns cells grouped by EXACT grid distance — 1, 6, 12 at
	// k=0,1,2 — not the filled disks GridDisk gives (1, 7, 19). The grouping
	// is what the distance penalty is indexed by, so it must survive to the
	// Candidate.
	rings, err := ix.Rings(p.Hex, p.MaxK)
	if err != nil {
		return nil, nil, fmt.Errorf("rings for %s: %w", p.Hex, err)
	}

	for k, cells := range rings {
		for _, cell := range cells {
			// Stop promptly if the worker is shutting down rather than reading
			// another 19 cells nobody will use.
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}

			candidates, err := gatherCell(ctx, st, cell, k, p)
			if err != nil {
				return nil, nil, err
			}

			if k == 0 {
				centre = append(centre, candidates...)
			} else {
				ring = append(ring, candidates...)
			}
		}
	}

	// Sizes the batch cap and warns when a hex is too dense for it: a hex
	// consistently above the cap means its newest users never reach the front
	// (04 §15.3).
	obs.QueueDepth.Observe(float64(len(centre)))

	return centre, ring, nil
}

// gatherCell reads one cell and turns its members into candidates.
func gatherCell(
	ctx context.Context,
	st *store.Store,
	cell string,
	k int,
	p GatherParams,
) ([]scoring.Candidate, error) {
	// Oldest first — the fairness guarantee, free from the ZSET score.
	ids, err := st.OldestN(ctx, cell, p.Cap)
	if err != nil {
		return nil, fmt.Errorf("oldest %d in %s: %w", p.Cap, cell, err)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	// One MGET for the whole cell rather than a GET per user. This is the one
	// extra round trip the member/payload split costs, and it is negligible
	// against a 15s tick (04 §3.4).
	payloads, err := st.GetPayloads(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("payloads for %s: %w", cell, err)
	}

	out := make([]scoring.Candidate, 0, len(payloads))
	for _, payload := range payloads {
		out = append(out, candidateFor(payload, k, p))
	}
	return out, nil
}

// candidateFor attaches the ring the user was found in and the reach they have
// earned.
//
// Ring and K are different things and both are needed. Ring is WHERE they are,
// relative to this centre, and indexes the distance penalty. K is HOW FAR they
// have agreed to look, from their own wait time, and gates the symmetry rule.
func candidateFor(payload *models.QueuePayload, k int, p GatherParams) scoring.Candidate {
	// JoinedAt is duplicated into the payload precisely so this needs no
	// ZSCORE per user after the MGET (04 §3.3).
	attempt := scoring.Attempt(payload.JoinedAt, p.Now, p.Tick)

	return scoring.Candidate{
		Payload: payload,
		Ring:    k,
		K:       scoring.RingFor(attempt, p.AttemptsPerK, p.MaxK),
	}
}
