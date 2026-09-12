# Spatial Pooling Service — Complete Design

**Project:** Blind Dating App — Real-Time Matchmaking Subsystem
**Service:** Spatial Pooling Service (Go / Gin)
**Status:** Design frozen. Implementation in progress.
**Repo path:** `blind-dating-app/matchmaking/`
**Module:** `github.com/Anvesh-2095/blind-dating-app/matchmaking`

This document is self-contained. Reading only this file is sufficient to understand the Spatial Pooling Service: what it does, why every decision was made, what it rejects and why, and what remains open.

---

# Table of Contents

1. [Summary](#1-summary)
2. [Product Context](#2-product-context)
3. [Original Decisions](#3-original-decisions)
4. [Architecture](#4-architecture)
5. [Redis Keys & Data Structures](#5-redis-keys--data-structures)
6. [HTTP Endpoints](#6-http-endpoints)
7. [The Matching Engine Interface](#7-the-matching-engine-interface)
8. [Rejection of Alternatives](#8-rejection-of-alternatives)
9. [Configuration](#9-configuration)
10. [Metrics](#10-metrics)
11. [Open Questions & Deferred Work](#11-open-questions--deferred-work)
12. [Full Decision Register](#12-full-decision-register)

---

# 1. Summary

## 1.1 The problem

A blind dating app matches two strangers on trait compatibility and drops them into an anonymous chat. Matching must be **geographically local** — people will meet in person, so a match 400 km away is worthless — and it must **not collapse under load**, because the naive implementation is a database query per waiting user per second.

The naive approach fails in a specific way. Holding "currently searching" users in SQL and running `SELECT * WHERE searching = true` every second, then comparing every user against every other user, means the database does O(N²) work continuously for the entire user base. At any real scale this bottlenecks immediately, and it does so on the database — the hardest component to scale horizontally.

## 1.2 What the Spatial Pooling Service solves

It is the **ingestion half** of matchmaking. Its single responsibility:

> Take a user's coordinates and trait vectors, place them in the correct geographic queue in Redis, and hold a connection open so the result can be pushed back to them.

It performs no matching. It computes no similarity scores. It never reads Postgres.

By converting GPS coordinates into a hexagonal grid cell (Uber H3), the global user base is partitioned into thousands of small, independent pools. A worker processing Guwahati never touches data for Mumbai. Each pool is small enough that O(N²) comparison inside it is trivial — 500 users is 125,000 comparisons, roughly 25 ms in Go.

## 1.3 Why it is a separate service from the matching engine

Ingestion and matching have opposite performance profiles:

| | Pooling | Matching Engine |
|---|---|---|
| Workload | I/O-bound | CPU-bound |
| Scales on | concurrent connections | vector math throughput |
| Traffic shape | spiky (Friday 8 PM) | steady |
| Holds client connections | yes (SSE) | no |

Separating them means a traffic spike scales the cheap stateless HTTP tier without provisioning expensive compute, and a heavy matching batch never blocks a user from joining a queue.

## 1.4 One-paragraph description of the whole flow

A user taps "Find Match". The API Gateway authenticates them, checks they are not under a cooldown and have no open session, fetches their trait vectors from Postgres, and POSTs everything to the Pooling Service along with raw coordinates. Pooling converts the coordinates to an H3 resolution-7 cell, writes the payload to Redis, adds the user to that cell's sorted set scored by join time, registers the cell as needing attention, and holds an SSE stream open. The Matching Engine — a separate process — leases cells from the work registry every 15 seconds, reads the waiting users, scores every compatible pair, picks pairs greedily by descending score, and publishes the result over Redis Pub/Sub. The pooling instance holding that user's stream relays it to the client and closes the connection.

---

# 2. Product Context

The pooling service cannot be understood without the product rules that constrain it. These were decided in the same design process.

## 2.1 The product

- Users are matched **blind** — no photos, no names, no bio.
- They chat **asynchronously**, Instagram-style: messages persist server-side, the other person need not be online.
- After **25 messages**, either may propose a reveal; mutual consent unlocks profiles.
- At **48 hours**, reveal is **forced** unconditionally (unless someone rejected first).
- At **72 hours**, the session is cleaned up.
- **One blind session at a time.** A user with an open session cannot join a queue.
- Rejecting or ghosting incurs a **cooldown** during which matchmaking is blocked.

## 2.2 Why these matter to pooling

| Product rule | Consequence for pooling |
|---|---|
| One session at a time | Join must be rejected if a session is open — the gateway checks this |
| Cooldown after rejection | Join must be rejected during cooldown — server-side, not client-side |
| Async chat | A match does not require both users online, which removes the "both live" constraint entirely |
| Blind matching | Trait vectors are the only matching signal, so they must travel with the queue entry |

## 2.3 Penalty table (owned by chat service, listed for completeness)

Cooldowns fall **only on the party who caused the exit**. A rejected user, or one abandoned by a ghost, pays nothing and may requeue immediately.

| Event | Who pays | Cooldown |
|---|---|---|
| Explicit reject, early | rejecter only | 24h |
| Explicit reject, ≥25 messages **AND** ≥2h elapsed | nobody | none |
| Explicit reject, ≥24h elapsed | nobody | none |
| Leave without rejecting | ghost only | ghost path below |
| Ghost — 1st in 30 days | ghost only | 24h |
| Ghost — 2nd in 30 days | ghost only | 48h |
| Ghost — 3rd+ in 30 days | ghost only | 72h (capped) |
| Mutual 72h expiry, both silent | nobody | none |

**Why 25 messages needs the 2-hour floor:** without it, the optimal strategy is match → fire 13 junk messages → reject free → requeue. That makes rapid churn cheaper than honest early rejection, inverting the mechanic the cooldown exists to enforce. The time floor cannot be faked without actually waiting.

## 2.4 Ghost exit

Silence threshold scales with engagement:

| Messages exchanged | Partner must be silent for |
|---|---|
| < 10 | 30 minutes |
| ≥ 10 | 6 hours |

Measured from the **partner's last message**. If the partner never sent one, measured from **session creation** — otherwise a session where nobody spoke has no anchor and the rule is undefined. This case is common for overnight matches created while both users sleep.

Once crossed, the waiting user gets a **leave now** button that ends the session immediately. The silent party takes the penalty; the leaver takes none and may requeue instantly.

**Tie-break:** the deletion request is permitted only if the requester's own last message is more recent than the other party's. Without this, whoever opens the app first after mutual silence declares the other the ghost, and filing first becomes a strategy.

**Zero-message exception:** if neither party ever sent a message, the tie-break has nothing to compare. Either user may end the session once the threshold passes, and **neither is penalized** — mutual silence from the outset is a non-start, not a ghosting.

---

# 3. Original Decisions

## 3.1 Why H3 Resolution 7, not Resolution 8

**The original specification said resolution 8.** It was wrong.

| Resolution | Avg area | Avg edge | Human description |
|---|---|---|---|
| 5 | ~252 km² | ~8.5 km | city / metro |
| 6 | ~36 km² | ~3.2 km | district |
| **7** | **~5.2 km²** | **~1.2 km** | **neighbourhood cluster** |
| 8 | ~0.74 km² | ~0.46 km | single neighbourhood |

Resolution 8 covers 0.74 km² — roughly a few city blocks. People will readily travel 3–5 km to meet a date. Restricting the initial pool to a few blocks means:

1. Almost every hex is empty or holds one person, so nearly every search escalates immediately.
2. The escalation mechanism becomes the primary path rather than the fallback, which is a sign the base case is wrong.
3. Genuinely good matches 2 km away are invisible during the strictest phase of the ladder.

Resolution 7 at ~1.2 km edge means the base cell already covers a walkable area, and one ring of expansion reaches 3–4 km — matching real willingness to travel.

**Reach at resolution 7:**

| k | Cells searched | Approximate reach |
|---|---|---|
| 0 | 1 | ~1.2 km |
| 1 | 7 | ~3–4 km |
| 2 | 19 | ~6 km |

## 3.2 Why pooling is separate from matching

Covered in §1.3. The additional reasons:

**Statelessness differs.** Pooling holds SSE connections — it has per-connection state even though it has no shared state. The engine holds nothing at all. Merging them would mean the matching loop runs inside a process whose memory profile is dominated by idle connections.

**Deploy cadence differs.** The scoring algorithm will change often as metrics arrive. The ingestion path will barely change. Separate deployables mean tuning the engine does not risk dropping every held connection.

**Failure isolation.** A panic in the scoring code takes down matching but not the ability to join a queue. Users see "still searching" rather than an error.

**What they share:** Redis keys, the queue payload struct, and the Lua scripts. That shared surface is why they live in **one Go module with two binaries** rather than two modules — see §3.5.

## 3.3 Why k-ring expansion, not hierarchical roll-up

The original design escalated by promoting users up the H3 resolution hierarchy: res 7 → res 6 → res 5. This was rejected for three independent reasons, any one of which is sufficient.

### Reason 1: H3 parents do not contain their children

Hexagons cannot be subdivided into hexagons. H3's parent/child relationship is approximate — `cellToChildren` returns 7 cells that only roughly tile the parent, with overlap and gaps at boundaries. Treating the parent as "the same area, larger" is geometrically false.

### Reason 2: Roll-up expands toward an arbitrary centroid

A user standing 200 m from the edge of their res-7 cell has near neighbours in adjacent cells. Those neighbours may sit under a **different** res-6 parent. Promoting the user to their parent expands the search toward that parent's centre — which may be *away* from the people closest to them.

k-ring expansion is radial around the **user's own cell**, which is what "search a wider area" actually means.

### Reason 3: Roll-up strands pairs — the decisive flaw

Concretely:

```
12:00:00  User A joins res-7 cell X
12:01:00  No match. A is promoted to res-6 cell P (parent of X)
12:01:30  User B joins res-7 cell X
```

A and B are standing in the same neighbourhood. They will **never be compared**, because the engine scans cell X and cell P as separate queues, and A is no longer in X.

This is the worst possible failure in a sparse city — exactly the condition escalation exists to handle.

### How k-ring works instead

- Every user stays in their res-7 cell for the entire search.
- Their permitted radius `k` grows with wait time: k=0, then k=1, then k=2.
- When the engine processes cell X, it gathers X plus its k-ring neighbours.
- A at k=1 and B at k=0 are both candidates in X, and A is additionally a candidate when neighbouring cells are processed.

Nobody is stranded. Widening is free and invisible to the user.

### The symmetry rule

A pair may form only if **both** users' current k covers the grid distance between them. Otherwise an impatient user at k=2 gets matched to someone 6 km away who has waited 10 seconds and has not agreed to that reach.

### Pentagons

Twelve cells per resolution are pentagons rather than hexagons. Around them `gridDisk` returns fewer neighbours, and some builds pad with zero values. Almost all pentagons sit in open ocean by design. Handle the shorter return gracefully; do not crash.

## 3.4 Why Go, not Spring Boot / Node / Python

### Versus Spring Boot (Java)

The rest of the backend is Spring Boot. This service is not, for one decisive reason: **it holds one long-lived connection per searching user.**

| | Java (traditional) | Go |
|---|---|---|
| Concurrency unit | OS thread | goroutine |
| Memory per unit | ~512 KB – 1 MB stack | ~2–8 KB, grows on demand |
| 10,000 idle connections | ~5–10 GB, thread-scheduler pressure | ~50 MB |
| GC pause profile | tens to hundreds of ms | sub-millisecond, concurrent |

At 10,000 concurrent searchers, the thread-per-connection model spends most of its memory on stacks for threads that are blocked doing nothing. Goroutines are scheduled in user space by the Go runtime and multiplexed onto a handful of OS threads.

Java's virtual threads (Project Loom, Java 21+) close much of this gap and would be a legitimate choice today. Go was chosen because the goroutine model is mature, the runtime footprint is far smaller (~10 MB binary, no JVM), and container startup is instant — which matters for a service that autoscales on connection count.

The second reason is **GC latency**. A stop-the-world pause of 200 ms on a service holding SSE streams delays every pending match notification by that amount. Go's collector is designed for sub-millisecond pauses.

### Versus Node.js

Single-threaded event loop handles I/O concurrency well, but the matching engine — sharing this module — is CPU-bound vector math. Node would need worker threads or a separate runtime for that half. Go handles both profiles natively.

### Versus Python

Rejected for the same CPU reason, plus the GIL. Python **is** used elsewhere in this architecture (AI profile builder, moderation service), where the workload is I/O-bound calls to LLM APIs and the ecosystem advantage is decisive.

### Language allocation across the system

| Service | Language | Reason |
|---|---|---|
| API Gateway, User Core | Spring Boot | Transactional business logic, mature ecosystem |
| **Spatial Pooling** | **Go** | **Connection concurrency** |
| **Matching Engine** | **Go** | **CPU-bound vector math, no GC pauses** |
| Chat Service | Go | WebSocket concurrency |
| AI Profile Builder | Python/FastAPI | LLM ecosystem, Pydantic structured output |
| Moderation | Python | NLP model ecosystem |

## 3.5 Why one Go module with two binaries

Pooling and the Matching Engine share:

- Redis key formats (`queue:h3:7:{hex}`, `mm:work`, `claim:{user_id}`)
- The queue payload struct and its exact JSON field names
- The Lua scripts
- Config keys

If these live in two separate modules, drift is silent. Rename a JSON field in pooling and the engine still unmarshals the old name, gets a nil vector, and — per the dynamic weight normalization — silently treats every user as having no data for that category. Nothing crashes. Match quality just degrades, and you find out weeks later from a metric.

In one module, the rename does not compile until both sides are fixed.

```
matchmaking/                      ← one go.mod
├── cmd/
│   ├── pooling/main.go           → binary 1, deployed independently
│   └── engine/main.go            → binary 2, deployed independently
└── internal/
    ├── config/ models/ store/ spatial/ obs/ events/   ← shared
    ├── auth/ pool/ reaper/                            ← pooling only
    └── engine/ scoring/                               ← engine only
```

Two binaries, two Dockerfiles, two deployments. Fully independent at runtime. Microservices is a **runtime** property, not a source-layout property.

**The escape hatch:** splitting later is mechanical — move the shared packages into their own module, publish, point both at it. Worth doing exactly when a second person starts owning one of the services, because that is when the version-bump friction starts paying for itself.

**The chat service is a separate module** — it shares almost nothing with matchmaking except Kafka event names, and that coupling is thin enough that duplicating a few structs is cheaper than a shared dependency.

## 3.6 Why the client sends lat/lng, not an H3 index

The original design had the client compute its own H3 index. Rejected:

1. **Spoofable.** A client-supplied hex can be any hex. Someone curls the endpoint with a Manhattan cell and matches globally.
2. **Version coupling.** The app would be pinned to a specific h3 library version and resolution. Changing resolution 7 → 6 would require a new app release.
3. **It removes the service's reason to exist.** GPS→H3 conversion is the pooling service's core job.

## 3.7 Why the payload is self-contained (zero-DB matchmaking)

The queue entry carries the user's trait vectors, not just their ID.

If the queue held only user IDs, the engine would need a database lookup per candidate. At 500 candidates per hex per 15-second tick across hundreds of active hexes, that is a continuous flood of reads on Postgres — the exact bottleneck this architecture exists to avoid.

Instead, the gateway reads vectors from Postgres **once** when the user presses "Find Match", and they travel with the queue entry. The engine runs entirely in memory against Redis.

**The constraint this imposes:** payload size directly determines Redis memory and network throughput. See §5.6.

## 3.8 Why batch matching every 15 seconds, not continuous greedy

The original design paired the first candidate above a threshold, continuously.

**The flaw:** continuous greedy pairs A–B at 0.72 and strands C with only a 0.4 partner, when A–C at 0.68 plus B–D at 0.71 was available and better for everyone.

A batch sees all candidates at once and can optimise across the whole set.

**Why this became affordable:** the original design required both users online simultaneously, so a 15-second delay was unacceptable. Asynchronous chat removed that constraint. The result is a session in an inbox, not a live room, so a 15-second batch tick is invisible.

**Why greedy descending, not Hungarian:** true maximum-weight bipartite matching is O(N³). At N=1000 that is ~10⁹ operations, which does not fit a 15-second tick across many hexes. Greedy — sort all pairs by score descending, walk the list, take any pair where both are unclaimed — is O(N² log N), typically within 5–10% of optimal, and about 30 lines of code. Revisit only if measurement shows a real quality gap.

## 3.9 Why SSE, not WebSocket

The connection carries `MATCH` and `EXHAUSTED` from server to client. The client's replies — choose overnight, exit, heartbeat — are ordinary POSTs.

| | SSE | WebSocket |
|---|---|---|
| Direction | server → client | bidirectional |
| Protocol | plain HTTP | upgrade handshake |
| Library needed | none | `gorilla/websocket` |
| Proxy traversal | works everywhere | needs upgrade support |
| Browser auto-reconnect | built in | manual |
| Keepalive | manual ping events | protocol-level ping/pong |

The traffic is genuinely one-directional, so WebSocket's bidirectional framing would be carrying nothing in one direction.

**What SSE costs:** no protocol-level ping/pong, so liveness rides on an explicit `POST /pool/heartbeat` plus TCP disconnect detection via the request context. Also, SSE over HTTP/1.1 counts against a browser's ~6-connections-per-origin cap — irrelevant for a native mobile client, relevant if a web client is ever built.

## 3.10 Why a held connection, not a webhook

A webhook is server→server. The client is a mobile app behind carrier NAT; you **cannot originate a connection to it**.

The held connection solves three problems with one mechanism:

1. Delivers the EXHAUSTED prompt.
2. Delivers the match result instantly.
3. **Disconnect is the liveness signal**, so it doubles as a heartbeat.

**Fallback** for clients that cannot hold one: `GET /pool/status` polling at 2 s plus an explicit heartbeat ping.

## 3.11 Why the attempt number is derived, not stored

The engine needs to know which attempt a user is on to pick the right k and score floor.

```
attempt = floor((now − joined_at) / tick) + 1
```

computed from the ZSET score. No counter is stored anywhere.

**Why not `INCR attempt:{user_id}`:**

| Situation | Derived | Stored counter |
|---|---|---|
| Engine keeping up | identical | identical |
| Hex unprocessed for 45 s | jumps to attempt 4, skips two floors | attempt 2, floors preserved |
| Lease expires, hex re-picked up | no effect | **double increment** |
| Worker retry | no effect | **double increment** |

Lease expiry and re-pickup are **normal** events in this design, not exceptional ones. A stored counter makes the engine non-idempotent against its own ordinary failure mode.

**The semantic argument:** the floor encodes the *user's* patience. From the user's side, 45 seconds is 45 seconds regardless of how many times the engine happened to look at them. If workers are overloaded, users are waiting longer in real time, and loosening faster is the correct degradation. A stored counter would hold them at a strict floor precisely when their wait is worst.

**Where derivation lies, and the fix:** under heavy load a user can cross `attempt > max_attempts` in wall-clock terms without ever having been evaluated at k=2 — and would then be told "we searched everywhere" when one ring was tried. One flag closes it:

```
Engine, when a user is evaluated at k = max_k:
    SET maxk_seen:{user_id} 1 EX 900

Before publishing EXHAUSTED, require BOTH:
    attempt > max_attempts
    maxk_seen:{user_id} exists
```

This is the only per-attempt state in the system, and it is **set once** rather than incremented.

## 3.12 Why the distance penalty, not an oscillating floor

A match 6 km away should have to be **better** than one 1 km away to be worth taking. Distance is a real cost to the user.

The instinct was to raise the score floor when the ring widens. That does not work:

- The floor cannot change **ordering** — greedy has already sorted by score, so the floor only truncates the bottom of a list.
- It judges the whole batch by one number, so a good nearby candidate gets rejected because a strict pass happened to be scheduled — and forms anyway 15 seconds later.

A **per-candidate penalty** does what was actually wanted:

```
effective_score(A,B) = raw_score(A,B) − distance_penalty[ring_of(B)]

distance_penalty:  k=0 → 0.00   (same hex,   ~0–1.2 km)
                   k=1 → 0.05   (adjacent,   ~1.2–3.5 km)
                   k=2 → 0.10   (two rings,  ~3.5–6 km)
```

Worked example at attempt 3 (floor 0.60):

| Candidate | Ring | Raw | Effective | Passes floor |
|---|---|---|---|---|
| X | k=1 | 0.70 | 0.65 | yes |
| Y | k=0 | 0.62 | 0.62 | yes |
| Z | k=1 | 0.63 | 0.58 | no |

Greedy takes X — better even after paying the distance cost. Z looked acceptable on raw score but is not worth 3 km.

Floors remain **monotonically decreasing**, so nothing that qualified at attempt N is ever disqualified at N+1.

**Store the raw score alongside the effective one** in match records. Tuning the penalty later requires knowing what the unpenalized score was.

## 3.13 Why the payload is not the ZSET member

Originally the payload JSON **was** the ZSET member. That breaks two paths:

- **Leave** needs `ZREM`, which addresses members by exact bytes. Removing a user would require reproducing their JSON byte-for-byte — same field order, same float formatting. Any drift and the `ZREM` silently removes nothing.
- **Re-attach** needs the user's existing `joined_at` to preserve queue position. With the payload as the member, finding it is an O(n) scan per reconnect.

**Member is `user_id`; payload lives in `payload:{user_id}`.**

| Operation | Payload-as-member | Split |
|---|---|---|
| Enqueue | `ZADD` json | `SET payload:{id}` + `ZADD` id |
| Leave | reproduce exact bytes | `ZREM key user_id` |
| Re-attach | O(n) scan | `ZSCORE` + `GET` |
| Engine gather | `ZRANGE` | `ZRANGE` then pipelined `MGET` |

Cost: one extra round trip per hex for the engine, negligible against a 15-second tick. Gains: trivial removal, O(1) re-attach, a much smaller ZSET, and a payload that can be updated without `ZREM`+`ZADD` resetting the score and therefore the attempt ladder.

## 3.14 Why vectors are an open map, not a fixed struct

Categories will grow. Beyond music, books, cinema, and travel, two subjective prompts are now in the design — `date_idea` ("your perfect date idea") and `affection` ("your way of showing love") — and more will follow.

```go
type Vectors map[string][]float64

// Has reports whether the user has usable data for a category — the I_k test.
func (v Vectors) Has(category string) bool {
	vec, ok := v[category]
	return ok && len(vec) > 0
}
```

Those two categories are the proof of the argument below: adding them cost one entry in `CATEGORY_WEIGHTS` and nothing else. Under a fixed struct they would have been a struct change plus a coordinated redeploy of both binaries — and a skewed deploy order would have silently zeroed the new category for every user until the second binary landed.

Adding a category then requires **no change to pooling and no change to the engine**. The gateway starts sending it, config gains a weight for it, and the dynamic weight normalization picks it up automatically. A fixed struct would force a coordinated redeploy of two services for every new prompt.

The authority on which categories count is the **weights config**, not the payload. A category in the payload but not the weights map is ignored. A category in the weights map but not a user's payload is treated as missing data — exactly the `I_k = 0` case.

**The one cost:** map lookups in the engine's hot loop. At 500×500 pairs × 8 categories that is ~2M lookups, roughly 40 ms of hashing — real, against a scoring step of ~25 ms. The fix is to resolve each map into a fixed-order slice once when loading candidates, ordered by the weights config; the inner loop is then slice indexing, identical in cost to struct field access, at ~500 lookups instead of 2M. Parse once, index many.

**The type-safety cost is smaller than it looks.** A mistyped map key fails silently in general, but no Go code here ever types a category name: pooling unmarshals whatever arrives and never inspects it, and the engine reads names from `CATEGORY_WEIGHTS`. The only entry point for a typo is that config string, validated at boot by `ParseWeights`. A struct catches the mistake at compile time, the map at boot time — both before a user is affected.

## 3.15 Why one PubSub connection per instance

The design said `SUBSCRIBE notify:{user_id}` on join. In go-redis, `client.Subscribe(...)` allocates a **dedicated TCP connection** — a connection in subscribe mode cannot serve normal commands, so it cannot come from the pool.

One per searching user means 10,000 concurrent searchers is 10,000 Redis connections. `maxclients` defaults to 10,000. The service would fail precisely when it started succeeding.

**Fix:** one `PubSub` object per pooling instance, with channels added and removed dynamically.

```go
ps := rdb.Subscribe(ctx)               // one connection, no channels yet
ps.Subscribe(ctx, "notify:user-abc")   // on join
ps.Unsubscribe(ctx, "notify:user-abc") // on leave
```

A single PubSub holds thousands of channel subscriptions over one connection. Messages arrive on one Go channel and an in-process `map[userID]chan` routes each to the right SSE stream.

Per-user channels are kept rather than one broadcast channel so **Redis does the filtering** — an instance is never woken for a user it does not hold.

## 3.16 Why `/join` is idempotent rather than returning 409

`SET searching:{user_id} NX` failing means the user is already queued. That happens on a double tap **or** a reconnect after a dropped stream. Neither is an error.

The correct response is to **re-attach**: subscribe to the notify channel, open the stream, return the **existing** `joined_at`, and do not `ZADD` again.

This preserves queue position across a reconnect, so the attempt ladder does not restart. Double-add protection is unchanged — you still never `ZADD` twice, you just do not error about it.

`409` is reserved for genuinely inconsistent state: the lock exists but no matching queue entry does.

## 3.17 Why a rolling deploy needed explicit handling

Connection drop is the liveness signal. So when an instance receives SIGTERM, every SSE stream it holds closes at once, and every one of those users looks like they walked away. **A rolling deploy would silently dequeue every user mid-search.**

Two mechanisms close this:

1. **Drain on SIGTERM.** Fail the readiness probe immediately so the load balancer stops routing new joins, then hold existing streams open for a drain window (default 60 s) before closing. Most searches complete within 90 s.
2. **Connection drop does not dequeue.** Let `hb:{user_id}` lapse on its own 30 s TTL, giving a reconnecting client a window to resume. The ghost reaper collects anyone who genuinely left.

## 3.18 Why Redis runs without AOF

Persistence in Redis is a **server-wide** setting — it cannot be scoped to individual keys. Rather than pay AOF's write cost on heartbeats and claims that do not need durability, nothing durable is kept in Redis at all.

| Key | If lost | Recovery |
|---|---|---|
| `queue:h3:7:{hex}` | searching users dropped | they are watching a spinner; they retry |
| `searching`, `hb`, `claim`, `prompted`, `maxk_seen` | short TTLs | self-healing |
| `cooldown:{user_id}` | cache miss | write-through; Postgres is the truth |
| `mm:work` | hexes unregistered | repopulated by the next join |
| `session_expiry` | **timers never fire** | **rebuild on boot** |

**The one exception:** `session_expiry` drives forced reveal at 48 h and cleanup at 72 h. Losing it silently strands sessions forever. On startup:

```sql
SELECT session_id, created_at FROM sessions WHERE status = 'ACTIVE';
```

then `ZADD session_expiry` at `created_at + forced_reveal_hours` and `+ session_cleanup_hours`. Idempotent — `ZADD` on an existing member overwrites the score.

## 3.19 Why the overnight queue is in Postgres, not Redis

The overnight batch must survive 8 hours and at least one deploy, so it needs durability. But putting it in Redis would force AOF on everything (§3.18).

More importantly, the batch **already** queries Postgres — it must re-validate that each enrolled user has no active session, no active cooldown, and is still verified. All three live in Postgres.

If the queue is in Redis, the batch reads 10,000 entries then asks Postgres about 10,000 users. If it is a Postgres table, the whole selection is one query with a join.

And the row does not need vectors at all — they are already in `user_vectors`:

```sql
CREATE TABLE overnight_queue (
    user_id     UUID PRIMARY KEY REFERENCES users(user_id),
    h3_res5     VARCHAR(16) NOT NULL,
    enrolled_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX ON overnight_queue (h3_res5);
```

Three columns instead of a 4 KB blob per user. The live queue needs the self-contained payload because the engine runs every 15 seconds and cannot afford a DB round trip. The overnight batch runs once a day — the zero-DB constraint simply does not apply to it.

**Enrollment path:** pooling handles the prompt response but holds no Postgres connection. It emits a Kafka `overnight-enrolled` event; Spring Boot, which already owns Postgres, performs the insert. Enrollment is not latency-sensitive.

## 3.20 Why Kafka, not RabbitMQ

| | Kafka | RabbitMQ |
|---|---|---|
| Model | retained, replayable log | broker; deleted on ack |
| Multiple independent consumers | consumer groups, native | needs exchange fan-out |
| Replay | yes | no |
| Telemetry firehose | designed for it | workable, not ideal |

Three consequences if RabbitMQ were used:

1. **`session-created` could not be the durable record.** Once the chat service acks, the message is gone — so the Pub/Sub drop fallback would have to rely on the Postgres `sessions` row instead.
2. **`chat-telemetry` and `chat-moderation-stream` become uncomfortable.** Every message in the app becomes an event, and replaying history to retrain the moderation model becomes impossible.
3. **Command-like events are fine either way.** `overnight-enrolled`, `match-rejected` — low volume, one consumer, no replay.

Kafka handles both profiles, which is why one broker rather than two.

## 3.21 Why SSE and push notifications are both needed

Pub/Sub reaches a user holding a stream right now. Most notifications reach users who are not:

| Trigger | Recipient state | Channel |
|---|---|---|
| Live match formed | watching a spinner | SSE |
| Search exhausted | watching a spinner | SSE |
| Overnight match at 4 AM | asleep | push |
| New message in async session | not in app | push |
| Reveal became available | anywhere | push |
| "Profile reveals in 4 hours" (t+44h) | anywhere | push |
| Session expiring / ghost threshold | not in app | push |

A **Notification Service** owns the push path — a separate deployable consuming Kafka and talking to FCM/APNs. Not a change to the engine: it already emits `session-created`, and this is simply another consumer group.

**One topic, multiple consumer groups.** Chat Service and Notification Service both subscribe to `session-created` with different `group.id` values. The engine must not know who its consumers are.

**Why Kafka cannot replace Pub/Sub for the SSE nudge:** the engine cannot know which pooling instance holds a given stream, and needs to reach that process in well under a second. Kafka would require every ephemeral instance to run its own consumer group — churning membership on every autoscale, committing offsets for a subscription meaningless after restart — to carry a message whose value expires in 200 ms.

**Suppressing the double notification:** after a successful SSE write, pooling sets `delivered:{session_id}` with a short TTL. The Notification Service consumes after a small delay and skips anything already marked delivered. Relying on the mobile OS to suppress foreground notifications is not portable across Android and iOS.

## 3.22 Why the exclusion list is last-50, not a bloom filter

Nothing in the original design stopped A and B being re-matched repeatedly after rejecting each other.

| | Last 50 IDs | Bloom filter |
|---|---|---|
| Size in payload | ~1.9 KB as JSON strings | ~90 bytes at 1% FP |
| Lookup | O(1), exact | O(k) hashes |
| False positives | none | yes — blocks valid strangers |
| False negatives | yes, past 50 | never |
| Removal | trivial | **impossible** |
| Debuggability | readable | opaque bitfield |

At n=50 a bloom filter saves a few hundred bytes and costs exactness, deletability, and readability. Bloom filters win at 100,000+ entries. Not here.

**Time-windowed plus count-capped:** everyone from the last 90 days, capped at 50 most recent. Recency is what matters.

**Hard rejections are separate and permanent.** If A explicitly rejected B post-reveal, that pair never re-forms. Small list, cheap to keep forever. The rolling window only covers soft outcomes — expired, ghosted, never revealed.

## 3.23 Why the cooldown is enforced server-side

The original design greyed out the client's button. That is not enforcement — anyone with curl bypasses the core product mechanic entirely.

The gateway checks `cooldown_until` before forwarding to pooling. One indexed lookup per search session, not per message. Cheap.

**Cache coherency:** `cooldown:{user_id}` must be **write-through**, not TTL-only. The cooldown is written by the Kafka rejection consumer; if the cache only expires lazily, a user who just rejected someone can requeue until the TTL lapses. The rejection handler writes Postgres **and** the cache in the same unit of work.

## 3.24 Why the work registry is a ZSET, not a SET

The engine needs to know which hexes have waiting users. `SCAN` with a pattern walks the entire keyspace and is discouraged in production.

A global `active_hexes` SET works but becomes a **hot key**: every join writes to it and every worker reads all of it each tick. At 50,000 active hexes that is 50,000 strings per tick per worker.

A ZSET scored by **next-due timestamp** means a worker reads only what is due:

```
ZRANGEBYSCORE mm:work -inf <now> LIMIT 0 1
```

**`ZADD NX` on registration is load-bearing.** A hex already registered has a due time the engine set, and a fresh join must not reset it. Without NX, a busy hex gets its poll time pushed back by every new joiner and might never be processed — popular areas would be the ones that never get matched.

## 3.25 Why claims are atomic but reads are not

Making the **read** atomic across hexes is impossible under Redis Cluster (cross-slot) and unnecessary. Making the **claim** atomic is trivial (single key) and sufficient.

- **Read phase** (non-atomic, pipelined): gather candidates from however many hexes, across however many slots. Results may be slightly stale.
- **Claim phase** (atomic, single key): `SET claim:{A} <worker> NX EX 10`, then B. If B fails, `DEL claim:{A}` and skip the pair.
- **Commit:** with both claims held, remove from queues and publish.

Staleness costs a wasted comparison, not a correctness bug. A user claimed by another worker fails the claim and is skipped.

**This is the decision that dissolves the entire geographic-versus-hash-partitioning tension.** Geographic adjacency and hash distribution are in direct opposition — no key scheme can preserve both. Because the claim needs no multi-key atomicity, the tension never arises.

## 3.26 Why `center hex owns the claim`

Overlapping rings mean pair (A,B) gets evaluated from A's centre **and** from B's centre — duplicate CPU and unnecessary claim contention.

**Rule:** when processing centre hex X, a worker may only *claim* users whose home hex is X. Ring users are candidates but never claimants. Every user is then owned by exactly one centre.

## 3.27 Why authentication is verified in-service

Pooling verifies the JWT itself rather than trusting the gateway.

**The critical part is where `user_id` comes from.** It comes from the token's `sub` claim, **never from the request body**. Reading it from the body would let any authenticated user enqueue as anyone by editing one JSON field — verification would be theatre.

The gateway remains trusted for the **vectors** (it read them from Postgres under its own authority) but not for identity.

**RS256, not HS256.** A shared HMAC secret means every service that can verify a token can also mint one, so a leak anywhere is a full compromise. With RS256 the auth service signs with the private key and pooling holds only the public key — it can verify but never forge.

## 3.28 Why demographic bucketing was rejected for v1

`queue:h3:7:{hex}:{gender}:{target}` would cut the O(N²) matrix substantially, since incompatible pairs never enter it.

Rejected because it **fragments sparse hexes** — a village with 6 searchers splits into 4 near-empty queues — and gets awkward beyond binary orientation models. The batch cap plus an in-memory hard filter is sufficient at this scale.

Recorded explicitly because **key formats are painful to migrate**.

## 3.29 Why Redis Cluster is deferred

A single Redis node handles 100,000+ operations per second. Build for that.

When sharding arrives, note that cross-slot multi-key operations fail — but the claim protocol needs no multi-key atomicity, so this stays a non-issue. **The one exception** is the empty-queue-delete Lua script, which needs `queue:h3:7:{hex}` and `mm:work` in the same slot. Hash-tag the hex when that day comes.

**Important:** the design doc writes keys as `queue:h3:7:{hex}` where `{hex}` is **placeholder notation**. Do not emit literal braces — in Redis Cluster `{...}` is hash-tag syntax and would change slot assignment.

---

# 4. Architecture

## 4.1 Position in the system

```
Client (mobile)
  │  POST /api/v1/pool/join   {lat, lng, vectors, ...}
  ▼
API Gateway (Spring Cloud Gateway)
  │  - JWT auth
  │  - cooldown check (cached, write-through)
  │  - active-session check  ── rejects if user already in a session
  │  - attaches vectors + seen-list from Postgres
  ▼
Spatial Pooling Service (Go / Gin)          ← stateless, horizontally scalable
  │  - verifies JWT independently
  │  - lat/lng → H3 res 7
  │  - atomic join lock
  │  - ZADD to hex queue
  │  - registers hex in work queue
  │  - holds SSE connection for prompts + result
  ▼
Redis
  ▲
  │  lease → read → score → claim → commit
Matching Engine (Go worker pool)            ← stateless, leased work, no region pinning
  │
  └─► Kafka `session-created`
         ├─► Chat Service          (group: chat)       — opens the session
         ├─► Notification Service  (group: notify)     — push for absent users
         └─► User Service          (group: user-core)  — overnight-queue eviction
```

**Statelessness.** Both Go services derive every Redis key as a pure function of input: `f(lat,lng) → h3 → key`. No shared memory, no leader election, no coordination. Any instance handles any request; any worker handles any hex. Killing an instance loses nothing but its held connections, and those reconnect.

## 4.2 Exact join sequence

1. **Gateway has already verified** cooldown, no active session, and attached vectors. Pooling trusts none of this for *identity* — it re-verifies the JWT.
2. **`SET searching:{user_id} 1 NX EX 900`.** If it fails, this is a **re-attach**, not an error — skip to step 6 and stream against the existing entry.
3. **`lat,lng → h3.LatLngToCell(res 7)`.** Reject out-of-range coordinates with 422.
4. **`ZADD queue:h3:7:{hex} <redis TIME> <user_id>`**, and `SET payload:{user_id} <json> EX 900`, pipelined.
5. **`ZADD mm:work NX <now> <hex>`** — register the hex as needing a pass.
6. **Open the SSE stream** and add `notify:{user_id}` to the shared PubSub. Hold both for the duration of the search.

## 4.3 What pooling receives from the client

```json
{
  "request_id": "uuid",
  "gender":     "M",
  "target":     "F",
  "age":        24,
  "age_min":    21,
  "age_max":    30,
  "latitude":   26.1445,
  "longitude":  91.7362,
  "seen":       ["uuid", "uuid"],
  "vectors": {
    "music":     [0.1, 0.4],
    "books":     null,
    "cinema":    [0.2, 0.8],
    "travel":    [0.5, 0.9],
    "date_idea": [0.7, 0.2],
    "affection": [0.4, 0.6],
    "chat_own":  [0.3, 0.1],
    "chat_pref": [0.7, 0.2]
  }
}
```

**No `user_id` field.** Identity comes from the JWT.

`date_idea` ("your perfect date idea") and `affection` ("your way of showing love") are the
subjective free-text prompts. Pooling treats them exactly like any other category — it never
inspects a vector's contents. See 04 §3.3.

## 4.4 What pooling writes to Redis

Per join:

| Command | Key | Value |
|---|---|---|
| `SET ... NX EX` | `searching:{user_id}` | `1` |
| `SET ... EX` | `payload:{user_id}` | payload JSON |
| `ZADD` | `queue:h3:7:{hex}` | score `joined_at`, member `user_id` |
| `ZADD NX` | `mm:work` | score `now`, member `hex` |
| `SET ... EX` | `hb:{user_id}` | `1` |

Per heartbeat: refresh `hb:{user_id}`.

Per leave: `ZREM` from queue, `DEL` payload / searching / hb.

Per SSE match delivery: `SET delivered:{session_id} 1 EX 300`.

## 4.5 Leave semantics

`DELETE /pool/leave` → `ZREM` from the hex queue, `DEL searching:{user_id}`, `DEL hb:{user_id}`. Immediate.

**A dropped connection is not a leave.** Closing the stream does not dequeue — `hb:{user_id}` is left to expire on its own 30 s TTL so a reconnecting client can resume its queue position. The ghost reaper collects anyone who does not come back.

## 4.6 Ghost reaping

A background goroutine sweeps for queue members whose `hb:{user_id}` has expired and removes them. With async chat this is a quality issue rather than a correctness one — a matched-but-absent user now just leaves a message in an inbox — but it still wastes a match slot, so keep it.

## 4.7 The empty-queue race

When a worker finds a hex empty and `ZREM`s it from `mm:work`, a concurrent join could land between the check and the removal, orphaning that user forever — no worker will ever look at their queue again.

**The emptiness check and the `ZREM` must be one Lua script.**

## 4.8 Graceful shutdown

On SIGTERM:

1. Fail the readiness probe → load balancer stops routing new joins.
2. Hold existing streams for `shutdown_drain_seconds` (default 60).
3. Close remaining streams; those users' `hb` lapses naturally and they reconnect.

---

# 5. Redis Keys & Data Structures

## 5.1 Complete key inventory

| Key | Type | Written by | Purpose |
|---|---|---|---|
| `queue:h3:7:{hex}` | ZSET | pooling | The pool. Score = join time, member = `user_id` |
| `payload:{user_id}` | STRING | pooling | Queue payload JSON. TTL = `join_lock_ttl` |
| `mm:work` | ZSET | pooling, engine | Registry of hexes needing a pass. Score = next-due |
| `searching:{user_id}` | STRING | pooling | Join lock. `SET NX EX 900` |
| `hb:{user_id}` | STRING | pooling | Heartbeat. `EX 30` |
| `claim:{user_id}` | STRING | engine | Pair claim. `SET NX EX 10` |
| `prompted:{user_id}` | STRING | engine | Idempotency guard for EXHAUSTED. `SET NX EX 600` |
| `maxk_seen:{user_id}` | STRING | engine | Records evaluation at k=max. `EX 900` |
| `notify:{user_id}` | Pub/Sub | engine publishes | Engine → pooling instance holding the stream |
| `session_expiry` | ZSET | chat service | Timer wheel. Score = due-at, member = session_id |
| `cooldown:{user_id}` | STRING | user service | Cached `cooldown_until`, write-through |
| `delivered:{session_id}` | STRING | pooling | Suppresses redundant push |

## 5.2 Exact key formats with examples

```
queue:h3:7:871f0d48affffff
payload:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071
searching:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071
hb:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071
claim:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071
prompted:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071
maxk_seen:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071
notify:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071
delivered:9c8b7a6d-5e4f-3a2b-1c0d-9e8f7a6b5c4d
mm:work
session_expiry
```

**No literal braces.** `{hex}` in the design doc is placeholder notation only; in Redis Cluster `{...}` is hash-tag syntax.

## 5.3 The queue ZSET

```
Key:    queue:h3:7:871f0d48affffff
Type:   ZSET
Score:  joined_at (Unix seconds, from Redis TIME)
Member: user_id
```

**Why a sorted set.** The score keeps the queue permanently ordered by join time with zero work on your part. "Oldest waiters first" — the fairness guarantee — is `ZRANGE 0 499`, one command.

**Why the score comes from Redis `TIME`, not the app clock.** Multiple pooling instances each have their own system clock. Even with NTP, seconds of drift is normal. Two things break otherwise:

1. **Ordering.** A user joining through a fast instance gets a score in the future and sorts behind someone who joined later. The oldest-first property quietly stops holding.
2. **The attempt ladder.** `attempt = floor((now − joined_at) / tick) + 1`. A `joined_at` that is 5 s too high makes the user look newer, so they sit at a stricter floor longer than they have actually waited.

Neither failure produces an error. One Redis, one clock, scores comparable by construction.

**Why the member is `user_id` and not the payload.** See §3.13.

**Automatic lifecycle.** Redis deletes a ZSET when its last member is removed. Queues are never created or destroyed explicitly — users' presence defines where they exist. This is the "lazy loading" property that avoids millions of empty queues. It is also the source of the empty-queue race in §4.7.

## 5.4 The queue payload

```json
{
  "user_id": "3f2a1b4c-...",
  "request_id": "uuid",
  "gender": "M",
  "target": "F",
  "age": 24,
  "age_min": 21,
  "age_max": 30,
  "hex": "871f0d48affffff",
  "joined_at": 1735689600,
  "seen": ["uuid", "uuid"],
  "vectors": {
    "music":     [...],
    "books":     [...],
    "cinema":    [...],
    "travel":    [...],
    "date_idea": [...],
    "affection": [...],
    "chat_own":  [...],
    "chat_pref": [...]
  }
}
```

Field notes:

- **`hex`** — the user's home cell, needed for the centre-hex-owns-the-claim rule.
- **`joined_at`** — duplicates the ZSET score deliberately. The engine reads payloads by `MGET` and would otherwise need a `ZSCORE` per user to derive the attempt number.
- **`seen`** — last 50 partners within 90 days. Checked in memory during matrix construction, so it costs nothing extra.
- **`vectors`** — an open map. A `null` or absent entry means no data for that category.
- **Lat/lng are absent.** They existed only to derive `hex`; keeping precise coordinates in a queue the engine reads would serve no purpose.

## 5.5 The work registry ZSET

```
Key:    mm:work
Type:   ZSET
Score:  next-due timestamp (Unix seconds)
Member: hex string
```

Pooling registers with `ZADD NX` so an existing due time is never reset. The engine leases with a Lua script that finds the oldest due hex and pushes its score forward in one atomic step.

## 5.6 Payload size constraint

Payload size directly determines Redis memory and network throughput. **Raw LLM embeddings must never enter the payload.**

A subjective text embedding is typically 1536 dimensions. As JSON floats, one such category costs roughly **20 KB per user**. At `batch_cap_per_side = 500`, one hex's `MGET` would pull 10 MB, every 15 seconds. That destroys the zero-DB property the payload exists to provide.

**Rule: the payload carries reduced *match vectors*, not raw embeddings.** The User & Profile service keeps the full embedding in `pgvector` for any other use and derives a compact vector — target **64–128 dimensions** — for matching. PCA fitted on the corpus, a trained projection, or int8 quantization all work; the choice belongs to profile creation.

Budget at 128 dims: ~1.7 KB per category; eight categories plus `seen` and scalars lands near 15 KB per user, so a 500-user `MGET` moves ~7 MB. Watch it as categories grow. The next lever after that is a binary payload encoding rather than JSON.

---

# 6. HTTP Endpoints

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/v1/pool/join` | Enqueue **and** open the SSE stream, in one request |
| POST | `/api/v1/pool/heartbeat` | Refresh `hb:{user_id}` |
| POST | `/api/v1/pool/overnight` | Enroll in the overnight batch, then close the stream |
| DELETE | `/api/v1/pool/leave` | Exit — identical before or after the prompt |
| GET | `/api/v1/pool/status` | Polling fallback when SSE is unavailable |
| GET | `/healthz` | Liveness probe |
| GET | `/readyz` | Readiness probe — fails first on SIGTERM |
| GET | `/metrics` | Prometheus scrape |

## 6.1 POST /api/v1/pool/join

**Enqueues and streams in one request.** Splitting into POST-then-GET leaves a window where the user is queued but nothing is subscribed to `notify:{user_id}` — a match landing in that gap publishes to zero subscribers and is lost, degrading to polling. One request closes the window and makes connection lifetime exactly equal queue lifetime, which is what makes disconnect a trustworthy liveness signal.

Cost: browser `EventSource` only issues GET, so a future web client needs `fetch` with a `ReadableStream` reader. Irrelevant for a native mobile client.

**Request:** see §4.3.

**Responses:**

| Code | Meaning |
|---|---|
| `200` + `text/event-stream` | Queued, stream open |
| `400` | Malformed JSON or missing required field |
| `401` | Missing, expired, or invalid token |
| `409` | Lock held but no matching queue entry — inconsistent state |
| `422` | Latitude outside ±90 or longitude outside ±180 |
| `503` | Redis unreachable |

`422` is deliberately distinct from `400`: a malformed body is a client bug, out-of-range coordinates are a data bug, and the logs should tell them apart.

**SSE events:**

```
event: queued
data: {"hex":"871f0d48affffff","joined_at":1735689600}

event: match
data: {"session_id":"uuid","request_id":"uuid"}

event: exhausted
data: {"options":["overnight","exit"]}

event: ping
data: {}
```

`queued` fires immediately so the client knows it is in. `ping` every ~20 s stops proxies reaping an idle connection — SSE has no protocol-level keepalive.

## 6.2 DELETE /api/v1/pool/leave

Explicit exit. `ZREM` from the hex queue, `DEL searching`, `DEL hb`. Immediate and idempotent.

Also used for the "exit" option on the EXHAUSTED prompt — there is no separate `/decision` endpoint, because exit is behaviourally identical to leaving.

## 6.3 POST /api/v1/pool/heartbeat

Refreshes `hb:{user_id}` with a fresh 30 s TTL. Required because SSE has no protocol-level ping/pong.

## 6.4 POST /api/v1/pool/overnight

Enrolls the user in the overnight batch, emits Kafka `overnight-enrolled`, closes the stream, dequeues.

**Gated on `prompted:{user_id}`.** Only valid after the prompt has fired; otherwise a user could call it at t=5 s and skip the live search entirely. Returns `409` if absent. That key already exists as the idempotency guard — one key, two purposes, no new state.

## 6.5 GET /api/v1/pool/status

Polling fallback at 2 s for clients that cannot hold a stream.

```json
{
  "state": "searching",
  "hex": "871f0d48affffff",
  "joined_at": 1735689600,
  "attempt": 3,
  "prompted": false
}
```

`state` is `"searching"`, `"matched"`, or `"not_found"`.

## 6.6 Authentication

Every endpoint except `/healthz`, `/readyz`, `/metrics` requires a valid RS256 JWT.

Middleware order: signature valid → `exp` not passed → `sub` present → stash `sub` in the Gin context.

**Implementation note — Gin's `required` and zero values.** `binding:"required"` means *"not the zero value"*, not *"field was present"*. For `Age int`, zero **is** the zero value, so `"age": 0` is rejected as missing. Harmless here — nobody is 0 years old — but a trap for any future field where zero is legitimate. For such a field use a pointer (`*int`): `nil` means absent, `0` means zero. The same applies to `bool`, where `false` is indistinguishable from unset.

---

# 7. The Matching Engine Interface

Pooling does not match. This section documents the contract so the pooling side is complete.

## 7.1 Engine loop, per tick per worker

1. **Lease work.** Lua: `ZRANGEBYSCORE mm:work -inf now LIMIT 0 1`, then `ZADD XX <now + lease>` on the same member. Single key, atomic, cluster-safe. A dead worker's lease simply expires and another picks the hex up.
2. **Gather.** Read the centre hex plus its k-ring, where each user's permitted k is a function of their own wait time. Reads are non-atomic and may be slightly stale.
3. **Cap.** Take the **oldest N per side** via `ZRANGE 0 N`. Default N = 500.
4. **Filter.** Drop pairs failing gender/target, mutual age range, `seen` list, or permanent hard-reject.
5. **Score.** Build the matrix. 500×500 ≈ 250k comparisons ≈ 25 ms in Go.
6. **Solve.** Greedy descending.
7. **Claim.** `SET claim:{A} <worker> NX EX 10`, then B. If B fails, `DEL claim:{A}` and skip.
8. **Commit.** `ZREM` both from their queues, `DEL searching/prompted/maxk_seen/payload`, emit `session-created` to Kafka, `PUBLISH notify:{user_id}`.
9. **Reschedule.** `ZADD mm:work` at `now + tick`, or Lua-guarded `ZREM` if the queue is empty.

## 7.2 Scoring

**Hard filters:** gender/target compatibility · mutual age range · `seen` (90 d / 50) · permanent hard-reject list · claim state.

**Dynamic weight normalization.** Let `K` = the set of vector categories, each with base weight `w_k` summing to 1.0. Let `I_k = 1` iff **both** users have data for category k.

```
                 Σ  I_k · w_k · CosineSim(V_k^A, V_k^B)
Score(A,B)  =  ─────────────────────────────────────────
                 Σ  I_k · w_k
```

A category neither user filled in drops out of both numerator and denominator — no penalty. If both users only have music and chat style, the divisor is 0.50 and those two normalize up to 100%.

**Chat style is dual-sided:**

```
S_chat = ½ [ cos(chat_own^A, chat_pref^B) + cos(chat_own^B, chat_pref^A) ]
```

**Edge case:** if `Σ I_k · w_k = 0` (no shared categories at all), the score is undefined. Treat as ineligible rather than dividing by zero.

**Distance penalty** applied per candidate by ring — see §3.12.

## 7.3 Timing ladder

Batch tick: **15 seconds**. Two attempts per k-ring level.

| Attempt | Wall clock | Ring | Approx reach | Score floor |
|---|---|---|---|---|
| 1 | 0–15 s | k=0 | ~1.2 km | 0.75 |
| 2 | 15–30 s | k=0 | ~1.2 km | 0.65 |
| 3 | 30–45 s | k=1 | ~3–4 km | 0.60 |
| 4 | 45–60 s | k=1 | ~3–4 km | 0.50 |
| 5 | 60–75 s | k=2 | ~6 km | 0.45 |
| 6 | 75–90 s | k=2 | ~6 km | 0.35 |

Floors are compared against the **effective** score, i.e. after the distance penalty. They decrease monotonically.

**All six attempts run automatically.** The engine exhausts every ring at every floor without asking the user anything.

## 7.4 The EXHAUSTED prompt

**Fires on an event, not a clock.** Sent when the engine completes attempt 6 without forming a match — not when the wall clock reads 90 s. A slow worker, an expired lease, or a contended hex can push attempt 6 past 90 s. Firing on the clock would prompt the user before the engine had finished trying.

Consequence: **pooling cannot own this timer.** Only the engine knows when a user's last attempt completed.

The prompt offers two options: **join the overnight queue**, or **exit**. There is no third "search wider" option — by this point there is nothing wider left to try at this resolution.

**While the user decides they stay in the queue** and the engine keeps evaluating them at k=2 / floor 0.35. It costs nothing, and a match arriving mid-dialog is free upside. The prompt must therefore be idempotent.

**If the user does not answer, the default is exit.** Never enrol someone in the overnight batch they did not choose.

## 7.5 Notification path

```
Pooling, on join:
    ps.Subscribe(notify:{user_id})        ← shared PubSub

Engine, on commit:
    PUBLISH notify:{user_id}  {"type":"MATCH","session_id":"..."}

Engine, on attempt 6 exhausted with no match:
    SET prompted:{user_id} 1 NX EX 600
    if NX succeeded:
        PUBLISH notify:{user_id}  {"type":"EXHAUSTED"}

Pooling, on message:
    route by user_id → that user's SSE stream
    MATCH:      write event, SET delivered:{session_id}, close, DEL searching
    EXHAUSTED:  write event, keep connection open
```

**Why Pub/Sub is acceptable despite being fire-and-forget.** Kafka `session-created` is the durable record. Pub/Sub is only the low-latency nudge. A dropped message means the client falls back to `GET /pool/status` polling and still finds its session — degraded latency, not lost data.

---

# 8. Rejection of Alternatives

Every "we decided against X because Y" in one place.

## 8.1 Rejected: hierarchical roll-up

**Because:** H3 parents do not cleanly contain children (hexagons cannot tile hexagons); roll-up expands toward an arbitrary parent centroid rather than radially around the user; and it **strands pairs** — a promoted user stops being compared against newcomers in their own cell, which is the worst failure in exactly the sparse conditions escalation exists for.

**Replaced by:** k-ring expansion at a fixed resolution, with k growing as a function of each user's own wait time.

## 8.2 Rejected: H3 resolution 8

**Because:** 0.74 km² is a few city blocks. People travel 3–5 km for a date. Nearly every hex would be empty, making escalation the primary path rather than the fallback.

**Replaced by:** resolution 7, ~5.2 km², ~1.2 km edge.

## 8.3 Rejected: Spring Boot for this service

**Because:** thread-per-connection costs ~512 KB–1 MB per held SSE stream; 10,000 searchers is 5–10 GB of mostly-idle thread stacks versus ~50 MB of goroutines. Plus GC pauses of tens to hundreds of milliseconds delay every pending match notification.

**Replaced by:** Go. (Java virtual threads would close much of this gap today and are a legitimate alternative; Go was chosen for maturity, a ~10 MB binary, and instant container start.)

## 8.4 Rejected: an in-process hashmap of queues

**Because:** it would make pooling stateful and, more importantly, invisible to the matching engine — which is a separate process. It would also require consistent-hash sharding at the router and lose the entire queue on restart.

**Replaced by:** Redis as the shared store with deterministic key derivation, so every instance computes the same key from the same input with no coordination.

## 8.5 Rejected: a shard-locator function

**Because:** go-redis's `ClusterClient` already caches the slot→node map and handles `MOVED` redirects; a hand-rolled locator would need its own invalidation. And it does not buy atomicity — Redis Cluster rejects multi-key operations across different **slots**, not different **nodes**.

**Replaced by:** claim-based atomicity, which needs no multi-key guarantees at all.

## 8.6 Rejected: client-supplied H3 index

**Because:** spoofable, couples the app to a library version and resolution choice, and removes the pooling service's reason to exist.

**Replaced by:** client sends lat/lng, server derives the cell.

## 8.7 Rejected: user-ID-only queue entries

**Because:** the engine would need a database lookup per candidate — a continuous flood of Postgres reads, which is the bottleneck this architecture exists to avoid.

**Replaced by:** self-contained payload carrying vectors.

## 8.8 Rejected: payload as the ZSET member

**Because:** `ZREM` addresses members by exact bytes, so leave would require reproducing JSON byte-for-byte; and re-attach would be an O(n) scan.

**Replaced by:** member is `user_id`, payload in a separate key.

## 8.9 Rejected: a fixed `Vectors` struct

**Because:** every new prompt category would force a coordinated redeploy of pooling and the engine.

**Replaced by:** `map[string][]float64`, with the weights config as the authority on which categories count.

## 8.10 Rejected: raw LLM embeddings in the payload

**Because:** 1536 dims ≈ 20 KB per category per user; a 500-user `MGET` would move 10 MB every 15 seconds.

**Replaced by:** reduced match vectors, 64–128 dims, produced by profile creation.

## 8.11 Rejected: a bloom filter for the `seen` list

**Because:** at n=50 it saves a few hundred bytes and costs exactness, deletability, and readability. Bloom filters win at 100,000+ entries.

**Replaced by:** last 50 within 90 days, plus a separate permanent hard-reject list.

## 8.12 Rejected: a global `active_hexes` SET

**Because:** it becomes a hot key — every join writes it, every worker reads all of it each tick.

**Replaced by:** `mm:work` as a ZSET scored by next-due time, so a worker reads only what is due.

## 8.13 Rejected: a stored attempt counter

**Because:** it double-increments on lease expiry and worker retry, which are **normal** events in this design, silently skipping score floors. And it measures the wrong thing — the floor should encode the user's patience, not how often the engine happened to look at them.

**Replaced by:** derivation from the ZSET score, plus a single `maxk_seen` flag to close the one case where derivation lies.

## 8.14 Rejected: an oscillating (high-low-high-low) score floor

**Because:** a floor can only truncate a list greedy has already sorted; it cannot change ordering, so it never actually prefers a near match over a far one. It also judges a whole batch by one number, rejecting a good nearby candidate because a strict pass happened to be scheduled — which then forms anyway 15 seconds later.

**Replaced by:** a per-candidate distance penalty, with monotone floors.

## 8.15 Rejected: the Hungarian algorithm

**Because:** O(N³) is ~10⁹ operations at N=1000, which does not fit a 15-second tick across many hexes.

**Replaced by:** greedy descending, O(N² log N), typically within 5–10% of optimal.

## 8.16 Rejected: WebSocket for the held connection

**Because:** the traffic is one-directional; bidirectional framing and a third-party library would carry nothing in one direction.

**Replaced by:** SSE, with an explicit heartbeat POST to cover the missing protocol-level ping.

## 8.17 Rejected: a webhook for match delivery

**Because:** a webhook is server→server, and the client is a mobile app behind carrier NAT — you cannot originate a connection to it.

**Replaced by:** a held SSE connection, which also doubles as the liveness signal.

## 8.18 Rejected: POST-then-GET for join

**Because:** it leaves a window where the user is queued but nothing is subscribed, so a match landing in that gap publishes to zero subscribers and is lost.

**Replaced by:** join enqueues and streams in one request.

## 8.19 Rejected: a `/decision` endpoint with a `choice` field

**Because:** "exit" is behaviourally identical to leaving — dequeue, `DEL searching`, close stream.

**Replaced by:** `/overnight` for the only genuinely new action; exit reuses `/leave`.

## 8.20 Rejected: 409 on double join

**Because:** `SET searching NX` failing means a double tap or a reconnect. Neither is an error, and returning 409 would reset queue position and restart the attempt ladder on every reconnect.

**Replaced by:** idempotent re-attach preserving `joined_at`. 409 reserved for genuinely inconsistent state.

## 8.21 Rejected: per-user `Subscribe()` calls

**Because:** each allocates a dedicated TCP connection; 10,000 searchers would exhaust the default `maxclients` of 10,000.

**Replaced by:** one shared `PubSub` per instance with channels added and removed dynamically.

## 8.22 Rejected: trusting the gateway for identity

**Because:** reading `user_id` from the request body would let any authenticated caller enqueue as anyone by editing one field.

**Replaced by:** in-service RS256 verification, `user_id` from the `sub` claim.

## 8.23 Rejected: HS256

**Because:** a shared secret means every service that can verify can also mint tokens; a leak anywhere is a full compromise.

**Replaced by:** RS256, public key only in pooling.

## 8.24 Rejected: client-enforced cooldown

**Because:** a greyed-out button is not enforcement; anyone with curl bypasses the core product mechanic.

**Replaced by:** server-side check at the gateway with a write-through cache.

## 8.25 Rejected: demographic bucketing in the queue key

**Because:** it fragments sparse hexes — a village with 6 searchers splits into 4 near-empty queues — and gets awkward beyond binary orientation models.

**Replaced by:** batch cap plus an in-memory hard filter. Recorded explicitly because key formats are painful to migrate.

## 8.26 Rejected: Redis with AOF enabled

**Because:** persistence is server-wide and cannot be scoped per key, so it would tax heartbeats and claims that need no durability.

**Replaced by:** no AOF; everything in Redis is reconstructible, with `session_expiry` rebuilt from Postgres on boot.

## 8.27 Rejected: the overnight queue in Redis

**Because:** it would force AOF, and the 4 AM batch already queries Postgres to re-validate eligibility — so a join is free and the row drops from ~4 KB to three columns.

**Replaced by:** a Postgres table, with enrollment via a Kafka event.

## 8.28 Rejected: RabbitMQ

**Because:** it deletes on ack, so `session-created` could not serve as the durable record behind Pub/Sub, and the telemetry stream wants a replayable log.

**Replaced by:** Kafka, one topic with multiple consumer groups.

## 8.29 Rejected: Kafka for the SSE nudge

**Because:** every ephemeral pooling instance would need its own consumer group, churning membership on every autoscale and committing offsets for a subscription meaningless after restart — to carry a message whose value expires in 200 ms.

**Replaced by:** Redis Pub/Sub, with Kafka as the durable record behind it.

## 8.30 Rejected: client-side / OS suppression of duplicate notifications

**Because:** foreground-notification suppression is not portable across Android and iOS.

**Replaced by:** a server-side `delivered:{session_id}` marker.

## 8.31 Rejected: separate Go modules for pooling and the engine

**Because:** they share key formats, the payload struct, and Lua scripts. Separate modules make drift silent — a renamed JSON field yields nil vectors and quietly degraded match quality rather than a compile error.

**Replaced by:** one module, two binaries. Microservices is a runtime property, not a source-layout property.

## 8.32 Rejected: region-pinned workers

**Because:** it would create hot spots (one worker owns Mumbai, another a village) and a manual rebalancing problem on every deploy.

**Replaced by:** leased work items with no pinning; any worker handles any hex.

## 8.33 Rejected: atomic cross-hex reads

**Because:** impossible under Redis Cluster (cross-slot) and unnecessary.

**Replaced by:** atomic single-key claims. This is the decision that dissolves the geographic-versus-hash-partitioning tension entirely.

---

# 9. Configuration

Nothing numeric is a constant. All values are environment variables parsed once at boot into a typed struct, with fail-fast validation.

```bash
PORT=8080
SHUTDOWN_DRAIN=60s

REDIS_ADDR=localhost:6379
REDIS_PASSWORD=
REDIS_DB=0

JWT_PUBLIC_KEY_PATH=./keys/jwt_public.pem

H3_RESOLUTION=7
MAX_K=2

BATCH_TICK=15s
ATTEMPTS_PER_K=2
SCORE_FLOORS=0.75,0.65,0.60,0.50,0.45,0.35
DISTANCE_PENALTY=0.00,0.05,0.10
BATCH_CAP_PER_SIDE=500

JOIN_LOCK_TTL=900s
PAYLOAD_TTL=900s
HEARTBEAT_TTL=30s
CLAIM_TTL=10s
WORK_LEASE_TTL=30s
PROMPTED_TTL=600s
MAXK_SEEN_TTL=900s
SSE_PING=20s
DELIVERED_TTL=300s

# engine only
CATEGORY_WEIGHTS=music:0.15,books:0.10,cinema:0.10,travel:0.10,date_idea:0.15,affection:0.15,chat_style:0.25
```

Owned elsewhere but listed for completeness: `seen_window_days`, `seen_max_entries`, `silence_threshold_low`/`_high`, `engagement_message_threshold`, `reveal_message_threshold`, `forced_reveal_hours`, `session_cleanup_hours`, `free_exit_hours`, `free_reject_min_messages`/`_min_hours`, `cooldown_hours`, `ghost_escalation[]`, `overnight_batch_hour`, `overnight_resolution`, `overnight_grace_hours`.

## 9.1 Validation rules enforced at boot

- `H3_RESOLUTION` in 0–15.
- `len(SCORE_FLOORS) == (MAX_K + 1) * ATTEMPTS_PER_K` — otherwise the engine indexes out of bounds in its hot loop.
- `SCORE_FLOORS` must be **non-increasing** — a rising floor silently breaks the "nothing that qualified at attempt N is disqualified at N+1" guarantee, and nobody would notice.
- `len(DISTANCE_PENALTY) == MAX_K + 1`.
- `HEARTBEAT_TTL < JOIN_LOCK_TTL` — otherwise a user could have a live heartbeat with no lock, and `/join` would enqueue them twice.
- `PAYLOAD_TTL >= JOIN_LOCK_TTL` — a payload expiring before its queue entry would strand the user.
- `CATEGORY_WEIGHTS` sums to 1.0 within float tolerance — §7.2 assumes it, and this is the one place a mistyped category name can enter the system.

Fail-fast matters: crashing at boot means the deploy fails visibly and the old version keeps serving. The alternative is a service that starts healthy, passes its readiness probe, and 503s on every request.

---

# 10. Metrics

Build these on day one. The timing table in §7.3 is the single biggest lever on user experience, and **every number in it is a guess** — none are grounded in data because there is none yet.

- Queue depth per hex (histogram)
- Wait-time-to-match (histogram) — drives the k-ring timings
- Match rate by k level and by attempt number — drives the floor values
- Raw vs effective score distribution of formed matches, split by ring — drives the distance penalty. If k=1 and k=2 matches almost never form, the penalty is too steep; if they form at the same rate as k=0, it is too shallow.
- Prompt reach rate (% of searches reaching attempt 6) and prompt option split
- Overnight queue size and next-morning match rate
- Session outcome distribution: revealed / rejected / ghosted / expired
- Ghost rate per user (the tail matters more than the mean)
- Claim contention rate (signals hexes too dense for the current cap)
- SSE connections held per instance
- Re-attach rate (a spike indicates connection instability)

---

# 11. Open Questions & Deferred Work

## 11.1 Genuinely open

**Nothing blocks the pooling service.** All decisions required to write it are made.

## 11.2 Owned by other services

| Item | Owner | Note |
|---|---|---|
| Base weights `w_k` per category | Profile creation + engine | Pooling treats vectors as opaque |
| Vector dimensionality per category | Profile creation | Constrained to 64–128 dims by §5.6 |
| Reduction method (PCA / projection / quantization) | Profile creation | |
| Overnight batch algorithm | Overnight batch service | Interface is decided and binding |
| Session state machine | Chat service | |
| Cooldown write-through implementation | User service | |
| Push notification delivery | Notification service | |

## 11.3 Deferred to v2

- LLM profile builder (FastAPI)
- ML catfish verification (stub returns `true` in v1)
- NLP moderation service
- Redis Cluster + hash tags
- Hungarian solver
- Bloom filters for `seen`
- Demographic bucketing in the queue key
- Chronic-ghost throttling beyond the escalation ladder
- Binary payload encoding if JSON size becomes a problem

## 11.4 Two honest caveats

**Every number in §7.3 and §3.12 is a guess.** The ladder timings, the score floors, the distance penalties — none are grounded in data. They are reasonable starting points and should be expected to move once §10's metrics have something in them. This is why they are config, not constants.

**The riskiest decision is one-session-at-a-time.** It makes session lifecycle the throughput ceiling for the whole product. A user can be locked out for hours by a partner who ghosts. The mitigations — the engagement-scaled silence threshold and the instant leave button — are the only ways out.

If it proves too punishing in practice, the fallback is already sketched: **one blind session, unlimited revealed ones.** The scarcity that matters is the pre-reveal chat; once both people have accepted and revealed, the thread is a normal chat and need not block anything. That change touches only the gateway's join-time validation — pooling and the engine are untouched.

---

# 12. Full Decision Register

Every architectural decision with the alternative it displaced.

### Storage & topology

| # | Decision | Rejected |
|---|---|---|
| 1 | Redis as shared store; keys derived as `f(lat,lng) → h3 → key` | In-process hashmap — stateful and invisible to the engine |
| 2 | Pooling and engine as separate deployables sharing only Redis | Merged stateful matchmaker — needs consistent-hash sharding, loses queue on restart |
| 3 | Pooling holds **no** Postgres connection | Direct DB reads — breaks the zero-DB property |
| 4 | Redis without AOF; all Redis state reconstructible | AOF on everything; two Redis instances |
| 5 | `session_expiry` rebuilt from Postgres on boot | Durable Redis — it is the one key whose loss is not self-healing |
| 6 | Overnight queue as a Postgres table | Redis — the batch already queries Postgres, so a join is free |
| 7 | Redis Cluster deferred; hash-tag as escape hatch | Sharding now — a single node does 100k+ ops/sec |
| 31 | One Go module, two binaries | Separate modules — silent drift on shared types |
| 54 | Kafka, not RabbitMQ | RabbitMQ deletes on ack; telemetry wants a replayable log |

### Keys & payload

| # | Decision | Rejected |
|---|---|---|
| 8 | Self-contained JSON payload | User ID only — forces a DB lookup per candidate |
| 9 | `seen` = last 50 within 90 days | Bloom filter — costs exactness and deletability at n=50 |
| 10 | Permanent hard-reject list, separate | One combined list — explicit rejections must never re-form |
| 11 | `mm:work` as a due-time ZSET | Global `active_hexes` SET — hot key |
| 12 | Score from Redis `TIME` | App-server clock — instances drift |
| 13 | No demographic bucketing | `...:{gender}:{target}` — fragments sparse hexes |
| 51 | ZSET member is `user_id`; payload separate | Payload as member — `ZREM` needs exact bytes, re-attach is O(n) |
| 52 | `vectors` as an open map | Fixed struct — every new category forces a coordinated redeploy |
| 53 | Reduced match vectors, 64–128 dims | Raw 1536-dim embeddings — ~20 KB per category per user |

### HTTP surface

| # | Decision | Rejected |
|---|---|---|
| 14 | SSE for the held connection | WebSocket — bidirectional framing for one-directional traffic |
| 15 | `/join` enqueues and streams in one request | POST-then-GET — a match in the gap publishes to no subscriber |
| 16 | `/join` idempotent; re-attach preserves `joined_at` | 409 on double join — resets position, restarts the ladder |
| 17 | Connection drop does not dequeue; `hb` TTL decides | Immediate dequeue — a rolling deploy drops every searcher |
| 18 | Drain window on SIGTERM, readiness fails first | Hard kill |
| 19 | No `/decision`; "exit" reuses `/leave` | A `choice` field — exit is identical to leaving |
| 20 | `/overnight` gated on `prompted:{user_id}` | Ungated — a user could skip the live search |
| 21 | RS256 in-service; `user_id` from `sub` | Trusting the gateway; HS256; body-supplied ID |

### Matching

| # | Decision | Rejected |
|---|---|---|
| 22 | H3 resolution 7 | Resolution 8 — a neighbourhood, not a dating radius |
| 23 | k-ring expansion at fixed resolution | Parent roll-up — strands pairs, expands non-radially |
| 24 | Batch every 15 s, greedy descending | Continuous first-pair-above-threshold |
| 25 | Greedy descending solver | Hungarian O(N³) — ~10⁹ ops at N=1000 |
| 26 | Oldest N=500 per side per tick | Random or newest-first |
| 27 | Leased work items, no region pinning | Region-pinned workers — hot spots, manual rebalancing |
| 28 | Centre hex owns the claim | Evaluate from both centres — duplicate CPU |
| 29 | Atomic claim, non-atomic reads | Atomic cross-hex reads — impossible under Cluster |
| 30 | Attempt derived from ZSET score | Stored `INCR` counter — double-increments on normal events |
| 32 | Per-candidate distance penalty | Oscillating floor — cannot reorder a sorted list |
| 33 | Monotone decreasing floors | Rising floor on ring widen |
| 34 | Symmetry rule: both users' k must cover the distance | One-sided |
| 35 | Prompt fires on engine event, not wall clock | Timer in pooling — it cannot know when attempt 6 completed |
| 36 | Redis Pub/Sub for the engine → client nudge | Direct write; Kafka |
| 37 | Empty-queue check and `ZREM` in one Lua script | Two commands — a concurrent join orphans that user |
| 55 | One shared `PubSub` per instance | `Subscribe()` per user — exhausts `maxclients` |

### Product rules constraining matchmaking

| # | Decision | Rejected |
|---|---|---|
| 38 | Asynchronous sessions | Synchronous chat — required both users live |
| 39 | One session at a time, blocking | Multiple concurrent — dilutes the rejection penalty |
| 40 | Server-side cooldown, write-through cache | Client-enforced — a greyed-out button is not enforcement |
| 41 | Cooldown falls on the causer only | Both parties — punishes someone for a decision they did not make |
| 42 | Free reject at (25 msgs **AND** 2 h) **OR** 24 h | Message count alone — 13 junk messages buys a free exit |
| 43 | Ghost ladder 24 / 48 / 72 h in a 30-day window | Flat penalty — silence must never be cheaper than honesty |
| 44 | Silence anchors to session creation when no messages exist | Anchor to last message — undefined for zero-message sessions |
| 45 | Zero-message sessions penalize nobody | Tie-break by last message — nothing to compare |
| 46 | Overnight slot consumed at creation | Consumed at first open — leaves the slot ambiguous for hours |
| 47 | Overnight grace window = creation + 6 h | 10 AM local — needs per-user timezones, breaks on cross-zone pairs |
| 48 | Overnight location staleness accepted | Re-confirm — would require waking the client at 4 AM |
| 49 | Batch re-validates eligibility at 4 AM | Trust the queue entry — 5+ hours stale by execution |
| 50 | Overnight eviction via the `session-created` consumer | `ZREM` in the engine — it holds no Postgres connection |

### Delivery

| # | Decision | Rejected |
|---|---|---|
| 56 | Notification Service as a separate Kafka consumer group | A second topic — the engine would know its consumers |
| 57 | SSE for present users, push for absent ones | Kafka for the SSE nudge |
| 58 | `delivered:{session_id}` marker suppresses the push | Client-side / OS suppression — not portable |
