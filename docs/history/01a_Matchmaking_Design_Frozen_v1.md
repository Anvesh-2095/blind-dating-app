# Matchmaking Subsystem — Frozen Design (v1)

**Scope:** Spatial Pooling Service, Matching Engine, and the session/penalty rules that constrain them.
**Status:** Design frozen. No code written yet.
**Supersedes:** parts of `Technical Specification — Real-Time Blind Matchmaking Platform`. Deviations listed in §10.

---

## 1. What Changed From the Original Spec

These are deliberate reversals. Anyone reading the old spec needs to know about them.

| # | Original | Now | Why |
|---|---|---|---|
| 1 | Start at H3 resolution 8 (~0.7 km²) | Start at **resolution 7** (~5.2 km², ~1.2 km edge) | Res 8 is a neighbourhood. People will travel 3–5 km for a date. |
| 2 | Hierarchical roll-up to parent hex | **k-ring expansion** at fixed res 7 | H3 parents don't cleanly contain children (hexagons can't tile hexagons), and roll-up expands toward an arbitrary parent centroid rather than radially around the user. Roll-up also strands pairs: a user promoted to the parent stops being compared against newcomers in their own cell. |
| 3 | Cooldown enforced client-side | **Server-side**, cached read at the gateway | A greyed-out button is not enforcement. Anyone with curl bypasses the core product mechanic. |
| 4 | Synchronous chat, both users live | **Asynchronous sessions**, Instagram-style | Removes the "both online now" constraint entirely. |
| 5 | Greedy first-pair-above-threshold, continuous loop | **Batch every 15s, greedy descending** | Continuous greedy pairs A–B at 0.72 and strands C at 0.4, when A–C 0.68 + B–D 0.71 was available to everyone. |
| 6 | Client sends H3 index | Client sends **lat/lng**; server derives the hex | Client-supplied hex is spoofable and couples the app to a library version and resolution choice. |
| 7 | Elo rating | Removed; replaced by dual-sided chat-style similarity | Already decided upstream. |

---

## 2. Service Topology (matchmaking path only)

```
Client
  │  POST /pool/join   {lat, lng, ...}
  ▼
API Gateway (Spring Cloud Gateway)
  │  - JWT auth
  │  - cooldown check (cached, write-through)
  │  - active-session check  ── rejects if user already in a session
  │  - attaches vectors + seen-list from Postgres
  ▼
Spatial Pooling Service (Go / Gin)          ← stateless, horizontally scalable
  │  - lat/lng → H3 res 7
  │  - atomic join lock
  │  - ZADD to hex queue
  │  - registers hex in work queue
  │  - holds SSE/WS connection for prompts + result
  ▼
Redis
  ▲
  │  lease → read → score → claim → commit
Matching Engine (Go worker pool)            ← stateless, leased work, no region pinning
  │
  └─► Kafka `session-created`
```

**Statelessness.** Both services derive every Redis key as a pure function of input (`f(lat,lng) → h3 → key`). No shared memory, no leader election, no coordination. Any instance handles any request; any worker handles any hex. Killing an instance loses nothing.

---

## 3. Redis Key Design

| Key | Type | Purpose | Notes |
|---|---|---|---|
| `queue:h3:7:{hex}` | ZSET | The pool. Score = join time, member = payload JSON | Score comes from Redis `TIME`, never the app server clock — multiple pooling instances would otherwise drift |
| `mm:work` | ZSET | Registry of hexes needing a pass. Score = next-due timestamp | Replaces a global `active_hexes` SET, which becomes a hot key at scale |
| `searching:{user_id}` | STRING | Join lock. `SET NX EX 900` | Atomic — one operation, no check-then-act race |
| `hb:{user_id}` | STRING | Heartbeat. `EX 30` | Reaper evicts on expiry |
| `claim:{user_id}` | STRING | Pair claim. `SET NX EX 10` | Single-key, therefore always atomic even under Redis Cluster |
| `prompted:{user_id}` | STRING | Idempotency guard for the EXHAUSTED prompt. `SET NX EX 600` | Stops re-publishing every tick while the user decides |
| `maxk_seen:{user_id}` | STRING | Marks that the user has actually been evaluated at k=max. `EX 900` | Gates the EXHAUSTED prompt; see §5.1 |
| `notify:{user_id}` | Pub/Sub channel | Engine → pooling instance holding the SSE stream | Fire-and-forget; Kafka is the durable record |
| `session_expiry` | ZSET | Timer wheel. Score = due-at, member = session_id | Drives 48h forced reveal and 72h cleanup |
| `queue:overnight:h3:5:{hex}` | ZSET | Overnight pool at coarse resolution | Must be durable (AOF) — survives 8h and a deploy. `ZREM` on live match (§14) |
| `cooldown:{user_id}` | STRING | Cached `cooldown_until` | Write-through on rejection, not TTL-only |

**On Redis Cluster (deferred).** Single node handles 100k+ ops/sec; build for that. If sharding ever happens, note that cross-slot multi-key ops fail — but §5's claim protocol needs no multi-key atomicity, so this stays a non-issue. The one exception is the empty-queue-delete race (§4), which needs `queue:h3:7:{hex}` and `mm:work` in the same slot. Hash-tag the hex when that day comes.

### 3.1 Queue Payload

Self-contained. The engine never touches Postgres.

```json
{
  "user_id": "uuid",
  "request_id": "uuid",
  "gender": "M",
  "target": "F",
  "age": 24,
  "age_min": 21,
  "age_max": 30,
  "joined_at": 1735689600,
  "seen": ["<16-byte uuids>"],
  "vectors": {
    "music":     [...],
    "books":     [...],
    "cinema":    [...],
    "travel":    [...],
    "chat_own":  [...],
    "chat_pref": [...]
  }
}
```

- A `null` vector means "user has no data for this category" and drives the dynamic weight normalization in §6.2.
- `seen` is **time-windowed + count-capped**: everyone from the last 90 days, capped at 50 most recent. Sent as raw 16-byte UUIDs, not 36-char strings — roughly 800 bytes.
- `request_id` correlates logs across pooling → matching → session.

**Why not a bloom filter for `seen`:** at n=50 it saves a few hundred bytes and costs exactness, deletability, and readability. Bloom filters win at 100k+ entries. Not here.

**Hard-reject list is separate and permanent.** If A explicitly rejected B post-reveal, that pair never re-forms. Small list, cheap to keep forever. The 50-entry rolling window only covers soft outcomes (expired, ghosted, never revealed).

---

## 4. Pooling Service Behaviour

### Join
1. Gateway has already verified cooldown, no active session, and attached vectors.
2. `SET searching:{user_id} 1 NX EX 900`. If it fails, the user is already queued → return 409. This is the double-add guard; it is a lock, not a check-then-act.
3. `lat,lng → h3.LatLngToCell(res 7)`.
4. `ZADD queue:h3:7:{hex} <redis TIME> <payload>`.
5. `ZADD mm:work NX <now> <hex>`.
6. Open the SSE stream and `SUBSCRIBE notify:{user_id}` (§5.1). Hold both for the duration of the search.

### The held connection: SSE

The client holds a **Server-Sent Events** stream open for the duration of the search. `text/event-stream` over plain HTTP, served via Gin's `c.Stream()`.

**Why SSE over WebSocket.** The traffic is genuinely one-directional — the server pushes `MATCH` and `EXHAUSTED`; the client's replies (choose overnight, exit, heartbeat) are ordinary POSTs. SSE is plain HTTP, so it traverses proxies without upgrade negotiation, needs no third-party library, and reconnects automatically in browsers. WebSocket would add `gorilla/websocket` and a bidirectional frame loop to carry traffic that only flows one way.

**What SSE costs.** No protocol-level ping/pong, so liveness rides on an explicit `POST /pool/heartbeat` refreshing `hb:{user_id}` (§3), plus TCP disconnect detection via the request context. Also: SSE over HTTP/1.1 counts against the browser's ~6-connections-per-origin cap. Irrelevant for a native mobile client, worth knowing if a web client is ever built.

### Why a held connection and not a webhook
A webhook is server→server. The client is a mobile app behind carrier NAT — you cannot originate a connection to it. The held connection solves three problems at once: it delivers the widen/overnight prompt, it delivers the match result instantly, and **disconnect is the liveness signal**, so it doubles as the heartbeat.

Fallback for clients that can't hold one: `GET /pool/status` polling at 2s plus an explicit `hb` ping.

### Leave
`DELETE /pool/leave` → `ZREM` from the hex queue, `DEL searching:{user_id}`. Also triggered automatically on connection drop.

### Ghost reaping
A background goroutine sweeps for queue members whose `hb:{user_id}` has expired and removes them. With async chat this is a quality issue rather than a correctness one — a matched-but-absent user now just leaves a message in an inbox — but it still wastes a match slot, so keep it.

### Empty-queue race
When a worker finds a hex empty and `ZREM`s it from `mm:work`, a concurrent join could land between the check and the removal, orphaning that user forever. **The emptiness check and the `ZREM` must be one Lua script.**

---

## 5. Matching Engine Loop

Per tick, per worker:

1. **Lease work.** Lua: `ZRANGEBYSCORE mm:work -inf now LIMIT 0 1`, then `ZADD XX <now + lease>` on the same member. Single key, atomic, cluster-safe. A dead worker's lease simply expires and another picks the hex up — this is what makes workers interchangeable and rules out region pinning (which would create hot spots and a manual rebalancing problem on every deploy).
2. **Gather.** Read the center hex plus its k-ring, where each user's permitted k is a function of their own wait time (§7). Reads are non-atomic and may be slightly stale — that's fine, staleness costs a wasted comparison, not correctness.
3. **Cap.** Take the **oldest N per side** via `ZRANGE 0 N`. Default N = 500. The timestamp score gives fairness for free; anyone deferred is by definition newer than everyone processed.
4. **Filter.** Drop pairs failing gender/target, mutual age range, `seen` list, or permanent hard-reject.
5. **Score.** Build the matrix (§6). 500×500 ≈ 250k comparisons ≈ 25ms in Go — comfortable inside a 15s budget with room for many hexes per worker.
6. **Solve.** Greedy descending (§6.3).
7. **Claim.** For each chosen pair: `SET claim:{A} <worker> NX EX 10`, then the same for B. If B fails, `DEL claim:{A}` and skip the pair.
8. **Commit.** `ZREM` both from their live queues, `ZREM` both from `queue:overnight:h3:5:*` (unconditional; no-op if not enrolled), `DEL searching:{...}`, `DEL prompted:{...}`, `DEL maxk_seen:{...}`, emit `session-created` to Kafka, push the result down both held SSE connections via `PUBLISH notify:{user_id}`.
9. **Reschedule.** `ZADD mm:work` at `now + tick`, or Lua-guarded `ZREM` if the queue is empty.

### Center-hex-owns-the-claim
When processing center hex X, a worker may only *claim* users whose home hex is X. Ring users are candidates but never claimants. Without this, pair (A,B) gets evaluated from both A's and B's center — duplicate CPU and unnecessary claim contention. With it, every user is owned by exactly one center.

### Why claim-based instead of atomic reads
Making the *read* atomic across hexes is impossible under Redis Cluster (cross-slot) and unnecessary. Making the *claim* atomic is trivial (single key) and sufficient. This is the design decision that dissolves the entire geographic-vs-hash-partitioning tension.

---

## 5.1 Engine → Client Notification Path

**The problem.** The engine is a separate process on a separate machine. The client's held connection lives on whichever *pooling* instance the load balancer happened to pick. The engine cannot write to it directly.

**The path:**

```
Pooling, on join:
    SUBSCRIBE  notify:{user_id}

Engine, on commit:
    PUBLISH  notify:{user_id}  {"type":"MATCH","session_id":"..."}

Engine, on attempt 6 exhausted with no match:
    SET prompted:{user_id} 1 NX EX 600     ← idempotency guard
    if NX succeeded:
        PUBLISH notify:{user_id}  {"type":"EXHAUSTED"}

Pooling, on message:
    write SSE event → client
    MATCH:      close connection, DEL searching:{user_id}
    EXHAUSTED:  keep connection open, await the user's choice
```

**Why the idempotency guard.** The user stays queued while deciding, so the engine will re-evaluate them on every subsequent tick and would otherwise re-publish `EXHAUSTED` every 15 seconds. `SET NX` makes the first publish win; the rest are no-ops.

**Why Pub/Sub is acceptable despite being fire-and-forget.** Kafka `session-created` is the durable record. Pub/Sub is only the low-latency nudge. A dropped message means the client falls back to `GET /pool/status` polling and still finds its session — degraded latency, not lost data.

### Attempt number is derived, not stored

`attempt = floor((now − joined_at) / tick) + 1`, computed from the ZSET score. No counter is kept anywhere.

**Why not a stored `INCR attempt:{user_id}` counter.** It's mechanically easy, but the two definitions diverge under load, and they diverge in the stored counter's disfavour:

| Situation | Derived | Stored counter |
|---|---|---|
| Engine keeping up | identical | identical |
| Hex unprocessed for 45s | user jumps to attempt 4, skips two floors | user at attempt 2, floors preserved |
| Lease expires, hex re-picked up | no effect | **double increment**, floor skipped |
| Worker retry | no effect | **double increment** |

Lease expiry and re-pickup are *normal* events in this design (§5), not exceptional ones. A stored counter makes the engine non-idempotent against its own ordinary failure mode.

**The semantic argument.** The floor encodes the *user's* patience — "you have been waiting 45 seconds, so a weaker match is now acceptable." From the user's side 45 seconds is 45 seconds regardless of how many times the engine happened to look at them. If workers are overloaded, users are waiting longer in real time, and loosening faster is the correct degradation. A stored counter would hold them at a strict floor precisely when their wait is worst.

**Where derivation lies, and the fix.** Under heavy load a user can cross `attempt > max_attempts` in wall-clock terms without ever having been evaluated at k=2 — and would then be told "we searched everywhere" when only one ring was tried. One flag, set once, closes this:

```
Engine, when a user is evaluated at k = max_k:
    SET maxk_seen:{user_id} 1 EX 900

Before publishing EXHAUSTED, require BOTH:
    attempt > max_attempts
    maxk_seen:{user_id} exists
```

If the widest ring hasn't actually been searched, the prompt waits until it has. This is the only piece of per-attempt state in the system, and it is set once rather than incremented.

### Non-response to the prompt

If the user does not answer, the default is **exit**. The connection drops, `searching:{user_id}` and `prompted:{user_id}` expire, and the user is removed from the queue. Never enrol someone in the overnight batch they didn't choose.



---

## 6. Scoring

### 6.1 Hard filters
Gender/target compatibility · mutual age range · `seen` (90d / 50) · permanent hard-reject list · claim state.

### 6.2 Dynamic weight normalization

Unchanged from the original spec. Let `K` = {music, books, cinema, travel, chat_style}, each with base weight `w_k` summing to 1.0. Let `I_k = 1` iff **both** users have data for category k.

```
                 Σ  I_k · w_k · CosineSim(V_k^A, V_k^B)
Score(A,B)  =  ─────────────────────────────────────────
                 Σ  I_k · w_k
```

A category neither user filled in simply drops out of both numerator and denominator — no penalty. If both users only have music and chat style, the divisor is 0.50 and those two normalize up to 100%.

**Chat style is dual-sided:**

```
S_chat = ½ [ cos(chat_own^A, chat_pref^B) + cos(chat_own^B, chat_pref^A) ]
```

**Edge case to handle:** if `Σ I_k · w_k = 0` (no shared categories at all), the score is undefined. Treat as ineligible rather than dividing by zero.

### 6.3 Distance penalty

Distance is a real cost to the user, so a distant candidate must be *better* to be worth taking. The penalty is applied per candidate, based on which ring that candidate was found in relative to the center hex being processed:

```
effective_score(A,B) = raw_score(A,B) − distance_penalty[ring_of(B)]

distance_penalty:  k=0 → 0.00   (same hex,   ~0–1.2 km)
                   k=1 → 0.05   (adjacent,   ~1.2–3.5 km)
                   k=2 → 0.10   (two rings,  ~3.5–6 km)
```

Both the greedy sort (§6.4) and the score floor (§7) operate on the **effective** score, never the raw one.

Worked example, attempt 3 (floor 0.60):

| Candidate | Ring | Raw | Effective | Passes floor |
|---|---|---|---|---|
| X | k=1 | 0.70 | 0.65 | yes |
| Y | k=0 | 0.62 | 0.62 | yes |
| Z | k=1 | 0.63 | 0.58 | no |

Greedy takes X — better even after paying the distance cost. Z looked acceptable on raw score but isn't worth 3 km.

**Why a penalty rather than a floor that rises when the ring widens.** An oscillating floor can only cut the bottom off a list greedy has already sorted; it cannot change the ordering, so it never actually prefers a near match over a far one. It also judges the whole batch by a single number, so a good nearby candidate gets rejected simply because a strict pass happened to be scheduled — and forms anyway 15 seconds later. The penalty is per-candidate, changes the sort order, and never delays a match that already qualified.

Store the raw score alongside the effective one in match records. Tuning the penalty later requires knowing what the unpenalized score was.

### 6.4 Greedy descending

Sort all surviving pairs by score descending; walk the list; take any pair where both users are still unclaimed.

O(N² log N), typically within 5–10% of optimal. True Hungarian is O(N³) — at N=1000 that's ~10⁹ ops, which does not fit a 15s tick across many hexes. Revisit only if measurement shows a real quality gap.

---

## 7. Timing & Thresholds

Batch tick: **15 seconds**. Two attempts per k-ring level.

| Attempt | Wall clock | Ring | Approx reach | Score floor |
|---|---|---|---|---|
| 1 | 0–15s | k=0 | ~1.2 km | 0.75 |
| 2 | 15–30s | k=0 | ~1.2 km | 0.65 |
| 3 | 30–45s | k=1 | ~3–4 km | 0.60 |
| 4 | 45–60s | k=1 | ~3–4 km | 0.50 |
| 5 | 60–75s | k=2 | ~6 km | 0.45 |
| 6 | 75–90s | k=2 | ~6 km | 0.35 |

Floors are compared against the **effective** score (§6.3), i.e. after the distance penalty. They decrease monotonically — nothing that qualified at attempt N is ever disqualified at attempt N+1. Reluctance to travel is expressed by the distance penalty, not by raising the floor back up when the ring widens.

**All six attempts run automatically.** The engine exhausts every ring at every floor without asking the user anything.

**The prompt fires on an event, not a clock.** It is sent when the engine completes attempt 6 (second pass at k=2) without forming a match — not when the wall clock reads 90s. These diverge: a slow worker, an expired lease that got re-picked up, or a contended hex can push attempt 6 past 90s. Firing on the clock would prompt the user before the engine had actually finished trying.

Consequence: **pooling cannot own this timer.** Only the engine knows when a user's last attempt completed. See §5.1.

The prompt offers two options: **join the overnight queue**, or **exit**. There is no third "search wider" option, because by this point there is nothing wider left to try at this resolution — the engine has already done everything it can.

This is a simplification of the original three-option design. The old ladder needed a prompt mid-way because widening meant physically moving the user between resolution queues, which was a decision with a cost. Under k-ring expansion, widening is free and invisible, so the only real decision left is the one the user actually has to make: wait until morning, or give up.

**While the user decides, they stay in the queue** and the engine keeps evaluating them at k=2 / floor 0.35. It costs nothing, and a match arriving mid-dialog is free upside. The prompt must therefore be idempotent — see §5.1.

### Symmetry rule
A pair may only form if **both** users' current k covers the distance between them. Otherwise an impatient user at k=2 gets matched to someone 6 km away who has waited 10 seconds and hasn't agreed to that reach.

### Why a decaying floor rather than no floor
One-session-at-a-time makes every match expensive — a bad pairing locks both users out for up to 72 hours. A user who waits for the overnight batch (city-wide, much deeper pool) is better served than one paired at 0.15 who burns two days on it. Below the k=2 floor, users go to overnight rather than being force-paired.

**Pentagons:** 12 cells per resolution are pentagons where `gridDisk` returns fewer neighbours. Almost all sit in ocean by design. Handle the shorter return gracefully; don't crash.

---

## 8. Session Lifecycle

One **blind** session at a time. Pooling rejects any join request from a user with an open session.

```
CREATED
   │
   ├── 25 messages ──────────────► REVEAL_AVAILABLE (either may propose; mutual consent unlocks)
   │
   ├── mutual consent (any time) ─► REVEALED
   │
   ├── t+44h ────────────────────► push: "your profile reveals in 4 hours"
   ├── t+48h ────────────────────► REVEAL_FORCED (unconditional)
   │
   ├── t+72h ────────────────────► AUTO_EXPIRED
   │
   ├── reject ───────────────────► CLOSED (see penalty table)
   └── ghost-exit ───────────────► CLOSED (see penalty table)
```

Forced reveal at 48h is a backstop, not the main path — the 24h free exit means anyone unenthusiastic leaves well before it fires. It only ever triggers on sessions where both parties are still engaged, or where someone has been inattentive for two full days.

### Ghost exit (instant)
Silence threshold, scaled by engagement:

| Messages exchanged | Partner must be silent for |
|---|---|
| < 10 | 30 minutes |
| ≥ 10 | 6 hours |

**Anchor.** The threshold is measured from the *partner's* last message. If the partner has never sent one, it is measured from **session creation** — otherwise a session where nobody has spoken has no anchor at all and the rule is undefined. This case is common for overnight matches, which are created while both users are asleep (§14).

Once crossed, the waiting user gets a **leave now** button. Tapping it ends the session **immediately** — no additional waiting period. The silent party takes the ghost penalty; the leaver takes none and may requeue instantly.

**Tie-break:** the deletion request is only permitted if the requester's own last message is **more recent** than the other party's. Without this, whoever opens the app first after mutual silence gets to declare the other the ghost — and filing first becomes a strategy.

**Zero-message exception.** If neither party has ever sent a message, the tie-break has nothing to compare and the rule is undefined. In that case either user may end the session once the threshold has passed, and **neither is penalized** — silence by both parties from the outset is a mutual non-start, not a ghosting. It increments `ghost_count` for neither.

---

## 9. Penalty Table

**Cooldowns apply only to the party who caused the exit.** A user who is rejected, or who is left by a ghost, pays nothing and may requeue immediately.

| Event | Who pays | Cooldown | Notes |
|---|---|---|---|
| Explicit reject, early | rejecter only | 24h | Default |
| Explicit reject, ≥25 messages **AND** ≥2h elapsed | nobody | none | Both conditions required |
| Explicit reject, ≥24h elapsed | nobody | none | Time alone is sufficient here |
| Leave without rejecting | ghost only | ghost path | Governed by §8 thresholds |
| Ghost — 1st in 30d | ghost only | 24h | Same as rejecting: no advantage to silence |
| Ghost — 2nd in 30d | ghost only | 48h | |
| Ghost — 3rd+ in 30d | ghost only | 72h | Capped |
| Mutual 72h auto-expiry, both silent | nobody | none | Increments `ghost_count` for both |

**Why 25 messages needs the 2h floor:** without it, the optimal strategy is match → fire 13 junk messages → reject free → requeue. That makes rapid churn cheaper than honest early rejection, inverting the mechanic the cooldown exists to enforce. The time floor is unfakeable without actually waiting.

**Schema additions:** `ghost_count INT`, `ghost_window_start TIMESTAMPTZ` on `users`.

### Deviation from original spec
The original spec set `cooldown_until` on **both** users when either rejected. That is now reversed — the rejected party pays nothing. Penalizing someone for a decision they didn't make was punishing the wrong person, and with ghosting separately and progressively penalized there is no longer a case for it.

Implementation note: the Kafka `match-rejected` consumer must carry the identity of the *rejecter*, not just the pair, or Spring Boot cannot apply this correctly.

---

## 10. Cache Coherency

`cooldown:{user_id}` must be **write-through**, not TTL-only. The cooldown is written by the Kafka rejection consumer; if the cache only expires lazily, a user who just rejected someone can requeue until the TTL lapses. The rejection handler writes Postgres *and* the cache in the same unit of work.

---

## 11. Configuration

Nothing numeric is a constant. All of the following are config:

`h3_resolution` · `batch_tick_seconds` · `attempts_per_k` · `max_k` · `score_floors[attempt]` · `distance_penalty[k]` · `batch_cap_per_side` · `heartbeat_ttl` · `join_lock_ttl` · `claim_ttl` · `work_lease_ttl` · `seen_window_days` · `seen_max_entries` · `silence_threshold_low` / `_high` · `engagement_message_threshold` · `reveal_message_threshold` · `forced_reveal_hours` · `session_cleanup_hours` · `free_exit_hours` · `free_reject_min_messages` / `_min_hours` · `cooldown_hours` · `ghost_escalation[]` · `overnight_batch_hour` · `overnight_resolution` · `overnight_grace_hours`

## 12. Metrics (build these on day one)

You cannot tune the timing table without them, and that table is the single biggest lever on user experience.

- Queue depth per hex (histogram)
- Wait-time-to-match (histogram) — drives the k-ring timings
- Match rate by k level and by attempt number — drives the floor values
- Raw vs effective score distribution of formed matches, split by ring — drives the distance penalty. If k=1 and k=2 matches almost never form, the penalty is too steep; if they form at the same rate as k=0, it's too shallow.
- Prompt reach rate (% of searches hitting 60s) and prompt option split
- Overnight queue size and next-morning match rate
- Session outcome distribution: revealed / rejected / ghosted / expired
- Ghost rate per user (tail matters more than mean)
- Claim contention rate (signals hexes too dense for the current cap)

---

## 13. Deferred to v2

LLM profile builder (FastAPI) · ML catfish verification (stub returns `true` in v1) · NLP moderation service · Redis Cluster + hash tags · Hungarian solver · bloom filters · demographic bucketing in the queue key · chronic-ghost throttling beyond the escalation ladder

**Demographic bucketing** (`queue:h3:7:{hex}:{gender}:{target}`) was explicitly considered and rejected for v1: it fragments sparse hexes — a village with 6 searchers splits into 4 near-empty queues — and gets awkward beyond binary orientation models. The batch cap plus an in-memory hard filter is sufficient at this scale. Noted here because key formats are painful to migrate.

---

## 14. Overnight Batch — Interface Decided, Internals Deferred

The batch's *own* algorithm is out of scope here. Its interface with the live matchmaking path is decided below and is binding.

- Must be **durable** (Redis AOF or a Postgres table) — it survives 8 hours and at least one deploy.
- Runs at ~4 AM, city-wide pool, coarse resolution (res 5).
- Wants a **different algorithm**: with the whole city in memory and no latency pressure, global max-weight matching is affordable and materially better than greedy.
- Location is up to 8 hours stale. **Decision: accept it, do not re-confirm.** Re-confirming would require waking the client at 4 AM, which defeats the purpose of an overnight batch. At res 5 the cell is large enough that overnight drift is mostly absorbed, and the alternative — dropping anyone whose location is stale — would empty the batch entirely.
- Delivery is straightforward now that chat is async — create the session, fire a push notification. (This was the blocking objection under the old synchronous design.)

### The session slot is consumed at creation

An overnight match occupies the user's single session slot the moment it is created at 4 AM, not when they first open it. Three consequences follow, and all three need handling:

**1. The batch must re-validate eligibility at execution, not trust the queue entry.** A user who joined the overnight queue at 11 PM may, in the intervening five hours, have found a live match, rejected someone and acquired a cooldown, or updated their profile. The queue payload is stale by definition. Before pairing anyone, the batch re-checks: no active session, no active cooldown, still verified. Anyone failing is dropped from the batch.

**2. A live match removes the user from the overnight queue.** If someone opts into overnight at 11 PM, tries a live search again at 1 AM, and matches — their overnight entry has to go. Otherwise the 4 AM batch either pairs them into a second session (violating one-at-a-time) or wastes a slot discovering they're ineligible.

**Rule:** the engine's commit step (§5, step 8) removes both users from the overnight queue alongside the live queues. This is a `ZREM` on the overnight key for each matched user, unconditional — cheap, and a no-op if they were never enrolled.

**3. Ghost penalties need a grace period.** Both users are asleep at 4 AM. Under the §8 anchor rule, the silence threshold runs from session creation, so by 8 AM a zero-message session is four hours past the 30-minute mark — either user could end it and, under the normal rule, the other would be penalized for not having opened the app at 4:30 AM. That is obviously wrong.

Overnight sessions therefore get a **grace window: creation + 6h.** No ghost penalty applies before it. Ending the session inside the window is a mutual non-start — no cooldown for either party, no `ghost_count` increment. After it, normal §8 rules apply.

Chosen over "10 AM local" because it needs no timezone handling. The batch would otherwise have to know each user's local offset, store it, and cope with a pair spanning two zones — for a boundary that is arbitrary either way. Creation + 6h is a single timestamp comparison and puts the window's end at 10 AM anyway for a 4 AM batch.

**Also note:** the 48h forced-reveal and 72h cleanup clocks both start at 4 AM, not at first open. A user who opens the session at 8 AM has already burned four hours of both. Acceptable, but it means the effective decision window is shorter than it looks for overnight matches.

---

## 15. Design Status

**Frozen.** Every decision blocking the Spatial Pooling Service and Matching Engine is made.

Base weights `w_k` and per-category vector dimensionality are owned by profile creation and the matching engine. Pooling treats vectors as opaque — it unmarshals into `[]float64`, never inspects them, and re-marshals into Redis. Neither blocks this service.

**Two honest caveats:**

*Every number in §6.3 and §7 is a guess.* The ladder timings, the score floors, the distance penalties — none are grounded in data, because there is none yet. They are reasonable starting points and should be expected to move once §12's metrics have something in them. This is why they are config, not constants.

*The riskiest decision is one-session-at-a-time.* It makes session lifecycle the throughput ceiling for the whole product. If it proves too punishing in practice, the fallback is already sketched: **one blind session, unlimited revealed ones.** That changes only the gateway's join-time validation — pooling and the engine are untouched.
