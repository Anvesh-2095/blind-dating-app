# Matchmaking Algorithm Design

**Scope:** The scoring, filtering, and pairing logic used by the Matching Engine — how two users in the same geographic pool get chosen for each other.
**Status:** Frozen (see `Matchmaking_Design_Frozen_v1.md`). This document explains and justifies that design in full, for anyone (human or LLM) who needs complete context without re-deriving it.
**Companion documents:** `00_Dating_App_Algorithm_Selection_Guide.md` (early exploration), `01_Building_Spatial_Pooling_Service.md` (ingestion service build), `01a_Matchmaking_Design_Frozen_v1.md` (the binding spec), `01b_Technical_Specification_Real-Time_Blind_Matchmaking_Platform.md` (system-wide spec, partially superseded by 01a).

---

## 1. Problem Statement

### 1.1 What does matchmaking need to do?

Given a pool of users who have all pressed "Find Match" in roughly the same geographic area at roughly the same time, the system must:

- Pair them up **two at a time**, respecting hard constraints (gender/target orientation, mutual age range, not already matched/rejected, not currently claimed by another in-flight pairing).
- Prefer pairs who are likely to have a good conversation, using whatever trait data (music, books, cinema, travel) and behavioral data (chat style) each user has supplied.
- Do this **without querying Postgres mid-computation** — the "zero-DB matchmaking" design means the full payload (vectors, gender, target, age) is already sitting in Redis by the time the engine looks at it. This keeps the hot path fast and removes database load as a bottleneck at scale.
- Do this **fast enough that a human waiting on a loading screen doesn't get bored** — the batch tick is 15 seconds, and a single worker thread has a hard budget of roughly that long to process a hex's worth of candidates.
- Do this **fairly** — nobody should wait indefinitely just because they're unlucky; the oldest waiters get priority, and if no good match exists nearby, the search radius widens automatically over time.
- Do this **without wasting a match slot** — because this app allows only one blind session at a time (§8 of the frozen design), a bad pairing is expensive: it locks both users out of trying again for up to 72 hours. This is the single biggest reason the algorithm cannot just grab the first pair that clears a low bar — a mediocre match here has a much higher cost than in an app where you can just swipe again five seconds later.

### 1.2 Why not just "random person"?

The whole premise of the app is that users chat *before* they see each other — chat is the only signal available pre-reveal. If pairing were literally random, a large fraction of matches would have nothing in common and nothing to talk about, and the user would burn their one active session slot on a conversation that was doomed before it started. Random pairing throws away the one piece of information the system actually has (the trait vectors) for no benefit — it doesn't make the system faster or fairer, it just makes matches worse. The "blind" part of blind dating is about withholding *photos and identity*, not about withholding *compatibility*.

### 1.3 Why cosine similarity?

Cosine similarity measures the angle between two vectors, not their magnitude — which is exactly what's wanted here. Two users could have very different overall activity levels (one lists five music genres, one lists fifteen) but still point in a very similar "direction" in trait-space, meaning their *relative* preferences match. Cosine similarity captures that; Euclidean distance would instead penalize users just for having answered more questions, which isn't the property we actually care about.

It's also cheap: computing it is a dot product and two norms, i.e. a handful of multiply-adds per pair. At the scale this system runs at (batches of up to 500 users per side, evaluated every 15 seconds, across potentially hundreds of hexes concurrently — see §2.2 below), the scoring function needs to be near-free per comparison, and cosine similarity on float vectors in Go is exactly that: on the order of 50–100 nanoseconds per calculation.

---

## 2. Algorithm Decisions

### 2.1 The three-layer approach

**Layer 1 — Hard filters.** Applied before any scoring happens, because they're cheap boolean checks and there's no reason to spend a floating-point comparison on a pair that's disqualified anyway. This layer drops any pair that fails:
- Gender/target compatibility (mutual — A wants B's gender and vice versa)
- Mutual age range (A's `age` inside B's `[age_min, age_max]` and vice versa)
- The `seen` list (a 90-day, 50-entry-capped rolling window of people already paired with, so the app doesn't keep re-suggesting the same person)
- The **permanent** hard-reject list (separate from `seen` — if A explicitly rejected B after a reveal, that pair never re-forms, full stop, no expiry)
- Claim state (a user already mid-claim by another worker this tick is untouchable)

**Layer 2 — Trait similarity.** For everyone who survives Layer 1, compute a weighted, dynamically-normalized cosine similarity across music, books, cinema, and travel vectors (§2.2 below covers the normalization).

**Layer 3 — Chat style.** Layered in as part of the same score, not a separate gate. Chat style is treated specially because it's *dual-sided*: it's not "how similar are our chat styles" but "how well does my chat style fit what you've historically preferred, and vice versa" (formula in §3).

These three layers aren't three separate passes over the data — Layers 2 and 3 are combined into one weighted formula (§3), and only Layer 1 is a true pre-filter.

### 2.2 Dynamic weight normalization — what if both users skip Books?

If trait categories were scored with fixed weights and a missing category just contributed zero, then skipping a profile section would *actively hurt* a user's match quality, which is backwards — an incomplete profile shouldn't be punished more than an complete-but-incompatible one. Instead, each category `k` (music, books, cinema, travel, chat_style) carries a weight `w_k`, and an indicator `I_k` is set to 1 only if **both** users in the pair have data for that category. Categories where `I_k = 0` drop out of **both** the numerator and the denominator of the score — they don't contribute zero, they simply don't exist for that comparison. The remaining categories' weights are then renormalized so they still sum to 1.0. The exact formula is in §3.

### 2.3 Greedy matching vs. the Hungarian algorithm

Once every surviving pair has a score, someone has to decide the actual pairing — and this is a genuine optimization problem, not just "take whoever scores highest first." Two candidate approaches were considered:

- **Hungarian algorithm (maximum-weight bipartite matching):** guarantees the mathematically optimal global pairing — the assignment that maximizes total score across everyone in the batch. But it runs in O(N³). At a batch cap of N=500 per side, that's on the order of 10⁹ operations — nowhere close to fitting inside a 15-second tick budget, especially once you account for potentially dozens of hexes needing processing by the same worker pool in that window.
- **Greedy descending:** sort all surviving pairs by score, walk down the sorted list, and take any pair where both members are still unclaimed. This is O(N² log N) (dominated by the sort), which at N=500 is comfortably fast — roughly 250,000 comparisons in about 25ms in Go, leaving huge headroom inside the 15-second tick even across many hexes.

Greedy typically lands within 5–10% of the Hungarian algorithm's optimal total score in practice, which is judged an acceptable trade for a ~1000x reduction in compute cost. The frozen design explicitly leaves the door open to revisiting this "only if measurement shows a real quality gap" (§12 metrics exist partly to answer that question) — this isn't a permanent decision, just the right one for now, before there's any data.

Notably, the **overnight batch** (run once nightly at ~4 AM, city-wide, coarse resolution) is explicitly called out as a place where the *opposite* trade-off applies: there's no 15-second latency pressure at 4 AM, the whole city's pool fits in memory, and global max-weight matching becomes affordable and worth using there. So the system isn't "greedy everywhere" — it's greedy specifically where latency is the binding constraint, and optimal where it isn't.

### 2.4 Distance penalty mechanics

A candidate found further away is a real cost to the user (more travel to meet in person eventually), so a distant candidate should have to be *better* on trait/chat compatibility to be worth taking over a closer, slightly-less-compatible one. The mechanism: subtract a fixed penalty from the raw score based on which "ring" (k-ring distance in the H3 hex grid) the candidate was found in relative to the hex currently being processed:

| Ring (k) | Distance | Penalty |
|---|---|---|
| k=0 | same hex, ~0–1.2 km | 0.00 |
| k=1 | adjacent, ~1.2–3.5 km | 0.05 |
| k=2 | two rings out, ~3.5–6 km | 0.10 |

This *effective score* (raw score minus penalty) is what feeds both the greedy sort and the score-floor comparison (§2.5) — never the raw score. This was a deliberate choice over the alternative of just raising the score floor when the search ring widens: a floor can only cut candidates off the bottom of an already-sorted list, it can't change the *order* of that list, so it can never actually prefer a close-but-good match over a far-but-slightly-better one. A per-candidate penalty does change the ordering, which is the whole point.

### 2.5 Score floor decay over time

As a user waits longer without a match, the minimum acceptable score should relax — otherwise someone in a sparse area could wait forever holding out for a 0.75 that will never appear. The floors decrease monotonically across six attempts (2 attempts per k-ring level, full table in §4), and once decreased, a floor is never raised back up — nothing that qualified at attempt N ever becomes disqualified at attempt N+1. This "give ground over time, never take it back" property is what makes the whole system converge toward *someone* eventually rather than oscillating.

---

## 3. The Formula

### 3.1 Hard filters (pre-score, boolean)

A pair (A, B) is eligible for scoring only if **all** of the following hold:
- Gender/target compatibility is mutual
- A's age falls within B's `[age_min, age_max]` and vice versa
- Neither has the other in their 90-day/50-entry `seen` window
- Neither has the other on their permanent hard-reject list
- Neither is currently held by another worker's `claim:{user_id}` lock

### 3.2 Trait + chat-style hybrid score

Let `K = {music, books, cinema, travel, chat_style}`, each with a base weight `w_k` such that `Σ w_k = 1.0`. Let `I_k = 1` if **both** users A and B have supplied data for category `k`, and `I_k = 0` otherwise.

```
                 Σ_{k∈K}  I_k · w_k · CosineSim(V_k^A, V_k^B)
Score(A,B)  =  ─────────────────────────────────────────────
                 Σ_{k∈K}  I_k · w_k
```

Where, for a standard trait category:

```
CosineSim(V_k^A, V_k^B) = (V_k^A · V_k^B) / (‖V_k^A‖ · ‖V_k^B‖)
```

**Chat style is dual-sided** — rather than comparing "how similar are our chat styles," it asks "how well does A's actual chat style match what B has historically preferred, averaged with the reverse":

```
S_chat = ½ · [ cos(chat_own^A, chat_pref^B) + cos(chat_own^B, chat_pref^A) ]
```

This `S_chat` is substituted in as the `CosineSim` term for the `chat_style` category in the main formula above.

**Edge case, made explicit:** if `Σ_{k∈K} I_k · w_k = 0` — meaning A and B share *zero* categories with data — the score is mathematically undefined (division by zero). The rule: treat this pair as **ineligible**, not as a score of zero. A pair with no shared data at all is not "a bad match," it's "unscoreable," and should be dropped the same way a Layer 1 filter failure would be.

### 3.3 Effective score (with distance penalty)

```
effective_score(A,B) = raw_score(A,B) − distance_penalty[ring_of(B)]
```

Both the greedy sort (§2.3) and the score-floor comparison (§4) always operate on `effective_score`, never `raw_score`. The raw score is still stored alongside it in match records — you need it later to tell whether the distance penalty value itself is well-tuned (see §7).

### 3.4 Worked example — full walkthrough with numbers

Say user A has filled out **music** and **chat style** but never got around to books, cinema, or travel. User B has filled out **music, books,** and **chat style**. Base weights (summing to 1.0): `w_music = 0.30`, `w_books = 0.25`, `w_cinema = 0.20`, `w_travel = 0.10`, `w_chat_style = 0.15`.

Step 1 — indicators: books needs *both* to have data; A doesn't, so `I_books = 0`. Cinema and travel: neither has data, so `I_cinema = I_travel = 0`. Music and chat_style: both have data, so `I_music = I_chat = 1`.

Step 2 — active weight sum (the denominator): `I_music·w_music + I_chat·w_chat = 0.30 + 0.15 = 0.45`.

Step 3 — say the actual cosine similarities come out to `CosineSim(music) = 0.82` and `S_chat = 0.60`.

Step 4 — numerator: `0.30 × 0.82 + 0.15 × 0.60 = 0.246 + 0.090 = 0.336`.

Step 5 — final score: `0.336 / 0.45 ≈ 0.747`.

Notice this is a high score built entirely from two categories — the missing books/cinema/travel data didn't drag it down at all, because those categories simply weren't part of the calculation for this pair. If A had instead been compared against a *third* user, C, who had filled out books, cinema, and travel but had a mediocre music match with A (say `0.40`) and no chat data recorded yet, the divisor would be `w_music` alone (`0.30`), and the score would be `(0.30 × 0.40) / 0.30 = 0.40` — evaluated purely on music, for better or worse, because that's the only category both A and C share.

### 3.5 The distance-penalty worked example (from the frozen design, reproduced for completeness)

At attempt 3 (score floor 0.60, per §4), a worker is comparing three candidates against a center-hex user:

| Candidate | Ring | Raw score | Effective score | Passes 0.60 floor? |
|---|---|---|---|---|
| X | k=1 | 0.70 | 0.65 | Yes |
| Y | k=0 | 0.62 | 0.62 | Yes |
| Z | k=1 | 0.63 | 0.58 | No |

Greedy takes **X**, even though it's 1.2–3.5 km away, because it's still the best *effective* score once the distance cost is paid. **Z** looked acceptable on raw score (0.63) but isn't worth the 3 km round trip once penalized down to 0.58 — it falls just short of the floor and is dropped for this attempt (it may still pass on a later attempt if the floor decays further).

---

## 4. Timing Table

Batch tick: **15 seconds**. Two attempts are made at each k-ring level before widening further.

| Attempt | Wall clock | Ring (k) | Approx. reach | Score floor |
|---|---|---|---|---|
| 1 | 0–15s | k=0 | ~1.2 km | 0.75 |
| 2 | 15–30s | k=0 | ~1.2 km | 0.65 |
| 3 | 30–45s | k=1 | ~3–4 km | 0.60 |
| 4 | 45–60s | k=1 | ~3–4 km | 0.50 |
| 5 | 60–75s | k=2 | ~6 km | 0.45 |
| 6 | 75–90s | k=2 | ~6 km | 0.35 |

**Why this exact progression:**

- **Two attempts per ring, not one.** A single attempt at a given radius only samples whoever happens to be in the queue at that exact 15-second tick. Giving each radius two passes means a user who just missed being paired on the first pass (say, someone else grabbed their best candidate a split second earlier) gets a second, slightly more lenient shot at the *same* geographic pool before the system gives up on that radius and looks further away. This also smooths out normal jitter in when new users happen to join the queue.
- **Radius widens *gradually*, not all at once.** Jumping straight from k=0 to k=2 on attempt 2 would mean a user could be paired 6 km away within 30 seconds — the whole point of trying k=0 first is that a nearby match, if one exists, is strictly preferable, so the system exhausts the cheap option before paying the distance cost of a wider search.
- **The floor decays roughly proportionally to how much the pool has grown.** Widening from k=0 to k=1 to k=2 roughly multiplies the candidate pool size at each step (more area, more people), so a slightly pickier floor at each new radius still yields more absolute candidates than the previous radius did at its own floor — the system isn't just "getting more desperate," it's calibrated so that widening the net and lowering the floor happen together in proportion.
- **Six attempts, then stop trying automatically.** After 90 seconds (attempt 6, second pass at k=2 — the widest ring this resolution tier reaches), there is nothing left to try at H3 resolution 7. This is exactly where the k-ring exhaustion hands off to the human: the user is offered the overnight batch or exit (§5, §6 below), because there's no wider option left except a full resolution change, which is handled separately by the overnight path rather than by continuing to loosen the same-resolution floor indefinitely.

**Note on why the prompt fires on an event, not the clock:** the EXHAUSTED prompt to the user is sent the moment attempt 6 actually completes — not when a wall-clock timer hits 90 seconds. Under load (a slow worker, a lease that expired and got picked up late, a contended hex), attempt 6 might genuinely finish later than 90 seconds of wall-clock time. Firing on the clock would prompt the user *before* the engine had actually finished trying everything it could — which would be lying to the user about how hard the system looked. This is why the attempt number itself is *derived* from `floor((now − joined_at) / tick) + 1` rather than tracked with a stored counter (see the frozen design §5.1 for the full argument — a stored counter double-increments on lease retries and understates how long the user has actually waited, which is exactly backwards).

---

## 5. Design Rationale

### 5.1 Why decaying floors instead of rising floors?

The floor only ever moves in one direction — down — as attempts progress. A design where the floor could rise back up (say, tightening again if the ring narrows for some reason) was never seriously on the table, because the entire point of the floor is to encode "how much has this specific user's patience earned them." Patience is monotonic — once someone has waited 45 seconds, they've waited 45 seconds, permanently, for the rest of this search. There's no scenario where it's correct to tell a patient user "actually, be pickier now" partway through.

### 5.2 Why a distance penalty instead of floor-based filtering on distance?

This point is worth restating because it's easy to conflate with the floor decay above, but it's a genuinely separate mechanism solving a separate problem. A floor is a **batch-wide** cutoff — one number applied to every candidate in a given attempt, regardless of how far away each one is. If you tried to encode "penalize distance" purely through the floor (e.g., "raise the floor back up whenever the ring widens, to compensate for the extra distance"), you'd run into two problems:
1. **It can't reorder anything.** A floor can only ever chop candidates off the bottom of a list that's already sorted by *raw* score. If a close, slightly-worse-scoring candidate and a far, slightly-better-scoring candidate are both above the floor, a floor-only system has no way to prefer the close one — it would take whichever scored higher on paper, distance be damned.
2. **It punishes the whole batch for one number.** A good nearby candidate could fail a floor that was only supposed to be strict because the *ring* happened to be wide that tick — even though that candidate wasn't the reason the ring had to widen. That candidate might just form the match 15 seconds later anyway once the tick moves on, having gained nothing from being blocked in between.

The distance penalty avoids both problems because it's applied **per-candidate**, baked directly into the score before sorting — so it actually changes who gets picked, not just who's allowed to be considered.

### 5.3 Why not optimize for maximum global happiness (Hungarian, every batch)?

This is really the same trade-off as §2.3, restated as a design philosophy: **global optimality is worth pursuing exactly when you can afford the compute, and not otherwise.** At 15-second, per-hex granularity, with potentially hundreds of hexes active at once, O(N³) Hungarian matching doesn't fit the budget — greedy gets ~90-95% of the value at roughly 0.1% of the cost. But the system isn't dogmatically greedy: the overnight batch, which runs once at 4 AM with the entire city's pool in memory and zero latency pressure, is explicitly the place where global max-weight matching is used, because there the trade-off flips. The lesson generalized: match the optimization strategy to the actual constraint you're under (latency vs. quality), rather than picking one algorithm and using it everywhere out of consistency.

---

## 6. Edge Cases

### 6.1 What if a user skips all profile sections?

If a user has genuinely zero trait data (no music, books, cinema, or travel, and no chat history yet either, e.g. immediately after signup with no manual profile fill-in), then for **any** pairing involving them, `I_k = 0` for every category, making `Σ I_k · w_k = 0`. Per §3.2, this is treated as **ineligible** rather than a score of zero — division by zero is never allowed to happen, and "no shared data" is explicitly not the same claim as "these two are a bad match." In practice, this means a completely empty profile can't be matched at all until it has at least one filled-in category that overlaps with *someone* in the pool — which is a reasonable product behavior (the onboarding flow should nudge users to fill in at least something before they can search).

### 6.2 What if both users only have chat style?

Then `I_chat_style = 1` and every other `I_k = 0`. The denominator collapses to just `w_chat_style` (e.g., 0.15 in the worked example weights above), and dividing the numerator (which is also just the chat-style term) by that same value normalizes the chat-style contribution up to 100% of the score. In effect: when only one category is shared, that category *is* the entire match decision — nothing else is diluting or supplementing it, because nothing else is present for both sides.

### 6.3 What if vectors are orthogonal (cosine similarity = 0.0)?

This is a genuinely different situation from a missing category, and it's worth being precise about the distinction since it isn't spelled out verbatim in the frozen design but follows directly from the formula: if both A and B **do** have data for category `k` (so `I_k = 1`), but their vectors happen to be orthogonal (cosine similarity of exactly 0.0), that category is **still counted in the denominator** — it doesn't drop out the way a missing category would. It contributes zero to the *numerator* (since the cosine term is zero), but its weight `w_k` still counts toward the divisor. The practical effect: an orthogonal category actively drags the score down relative to what it would have been if that category had been *absent* entirely, because you're now dividing by a larger denominator without a matching numerator contribution. This is the correct behavior — "we compared and found nothing in common" is meaningfully worse than "we never got to compare on this at all" — but it's worth flagging explicitly because it means the formula treats "shared but incompatible" and "unshared" very differently, and that distinction should be preserved in any future reimplementation.

---

## 7. Metrics to Measure

Per the frozen design (§12), these need to exist from day one, because the timing table and penalty values in §4 and §2.4 are explicitly acknowledged as untuned guesses (see §8 below) — without these metrics there is no way to ever correct them:

- **Queue depth per hex** (histogram) — tells you how sparse or dense different areas actually are, which is the real-world input the whole roll-up/widening design is meant to react to.
- **Wait-time-to-match** (histogram) — the single most direct measure of whether the timing table in §4 is well-calibrated.
- **Match rate by k-level and by attempt number** — if almost all matches form at k=0/attempt 1, the later attempts and their loosened floors may be unnecessary complexity; if very few form until k=2, the early floors may be too strict.
- **Raw vs. effective score distribution of formed matches, split by ring** — this is specifically what tells you whether the distance penalty values (0.00 / 0.05 / 0.10) are well-tuned. If k=1 and k=2 matches almost never actually form, the penalty is too steep and is filtering out matches that should have gone through. If they form at the same rate as k=0 matches, the penalty isn't doing anything and might as well not exist.
- **Prompt reach rate** (% of searches that hit the 90-second EXHAUSTED prompt) and the **split of which option users choose** (overnight vs. exit) — measures how often the system is actually failing to find anyone within the live search window, and what users do about it.
- **Overnight queue size and next-morning match rate** — measures whether the overnight fallback is actually solving the sparse-area problem it exists for.
- **Session outcome distribution** (revealed / rejected / ghosted / expired) — the ultimate measure of whether the *matching* (not just the pairing mechanics) is actually producing good pairs.
- **Ghost rate per user** — the frozen design notes the *tail* matters more than the mean here (a small number of chronic ghosters matters more than a slightly-elevated average).
- **Claim contention rate** — signals whether a given hex is too dense for the current batch cap (N=500 per side), which would show up as workers frequently losing claim races.

---

## 8. Known Limitations

- **Every number in §4's timing table and §2.4's distance penalty is a guess.** None of the floors, the ring reach estimates, or the penalty values are grounded in real usage data yet — there simply isn't any. They're reasonable starting points, and the entire reason they're config values rather than hardcoded constants (per the frozen design §11) is that they're expected to move once §7's metrics have something real in them.
- **One-blind-session-at-a-time is the single riskiest product decision in the whole system**, independent of the algorithm itself. Because a bad pairing costs up to 72 hours of lockout, it makes session quality — and by extension, this scoring algorithm — the throughput ceiling for the entire product. If this proves too punishing in practice (e.g. metrics show high ghost/reject rates dominated by users who just wanted to try again quickly), the frozen design already sketches the fallback: **one blind session, unlimited revealed ones** — which only changes the gateway's join-time validation and leaves the pooling service and matching engine themselves untouched.
- **Greedy matching may need revisiting if metrics show a real quality gap** against what Hungarian matching would have produced — but per §2.3, this is deliberately deferred until there's evidence, not assumed upfront.
- **Distance penalty and floor values interact**, and neither can really be tuned in isolation — the "raw vs. effective score split by ring" metric (§7) exists specifically because you need to see both together to know whether the penalty is filtering the right things out.
- **H3 pentagons**: 12 cells per resolution are pentagons, where `gridDisk` (the k-ring lookup) returns fewer neighbors than a normal hexagon would. Almost all of these sit in ocean by geographic luck, but the engine still needs to handle the shorter return gracefully rather than crashing or assuming a fixed neighbor count.
- **Two architectural risks discussed alongside this design, both of which affect whether the algorithm above executes correctly rather than the algorithm's own logic:**
  - The roll-up mechanism (moving a user from one queue to a wider one as they wait) and the Matching Engine's claim step can race against each other if not made atomic — a user could theoretically be claimed for a match and rolled up to a different queue in the same moment. This needs a Lua script or Redis transaction to resolve; it was raised as an open item, not yet resolved in the frozen design.
  - Using the full JSON payload as the Redis ZSET *member* (rather than just the `user_id`, with the payload stored separately in a hash) makes roll-up and cancel-search operations fragile, because ZSET removal requires an exact byte-for-byte match of what was inserted. This doesn't change the *scoring* algorithm at all, but it directly affects whether the timing table in §4 can be implemented correctly — every "move this user to a wider ring" step depends on being able to reliably remove them from their current queue first.

---

*This document reflects the full state of the matchmaking algorithm design as discussed and frozen as of this thread. For the broader system context (services outside the matching path — chat, moderation, profile creation, Kafka topics), see `01b_Technical_Specification_Real-Time_Blind_Matchmaking_Platform.md` and `01a_Matchmaking_Design_Frozen_v1.md`.*
