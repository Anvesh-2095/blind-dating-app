# Matchmaking Subsystem — Frozen Design (v1)

**Scope:** Spatial Pooling Service, Matching Engine, and the session/penalty rules that constrain them.
**Status:** Design frozen. No code written yet.
**Supersedes:** parts of `Technical Specification — Real-Time Blind Matchmaking Platform`. Deviations listed throughout; see §1.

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
         ├─► Chat Service          (group: chat)         — opens the session
         ├─► Notification Service  (group: notify)       — push for absent users (§6.2)
         └─► User Service          (group: user-core)    — overnight-queue eviction (§15)
```

**Statelessness.** Both services derive every Redis key as a pure function of input (`f(lat,lng) → h3 → key`). No shared memory, no leader election, no coordination. Any instance handles any request; any worker handles any hex. Killing an instance loses nothing.

---

### 2.1 Technology & Runtime Decisions

| Concern | Choice | Rejected alternative |
|---|---|---|
| Language / framework | Go 1.21+, Gin | Spring Boot — JVM footprint and thread-per-connection are wrong for held SSE streams |
| Redis client | `github.com/redis/go-redis/v9` | Hand-rolled RESP; `ClusterClient` also handles future sharding transparently |
| Spatial indexing | `github.com/uber/h3-go/v4` | S2 — H3's `gridDisk` is the primitive the whole k-ring design rests on |
| JWT | RS256 verification, public key only | HS256 shared secret — any holder could mint tokens |
| Config | Environment variables, parsed once at boot into a struct | Config files — env vars are what containers hand you, and every value in §12 is already env-shaped |
| Logging | `log/slog` (stdlib, 1.21+), JSON handler, `request_id` on every line | Third-party loggers — no dependency needed since 1.21 |
| Metrics | Prometheus client, `/metrics` endpoint | Push-based — pull suits a horizontally scaled stateless service |
| Database | **None.** Pooling holds no Postgres connection | Direct DB access — the zero-DB property is what makes the engine fast; pooling must not break it |

**Pooling and the engine are separate deployables.** They share Redis and nothing else — no shared memory, no in-process calls. They scale independently: pooling on connection count, the engine on CPU.

### 2.2 Graceful shutdown

Connection drop is the liveness signal (§5), which creates a hazard nothing else in this design has: **a rolling deploy would silently dequeue every user mid-search**, because every SSE stream on the terminating instance closes at once.

Two mechanisms together close this:

**Drain on SIGTERM.** Fail the readiness probe immediately so the load balancer stops routing new joins, then hold existing streams open for a drain window (default 60s) before closing them. Most searches complete within 90s, so the majority finish untouched.

**`/join` is idempotent, not an error.** If `SET searching:{user_id} 1 NX EX 900` fails, the user is already queued — which happens on a double tap *or* a reconnect after a dropped stream. Neither is an error condition. The correct response is to re-attach: `SUBSCRIBE notify:{user_id}`, open the stream, return the **existing** `joined_at`, and do not `ZADD` again.

This preserves queue position across a reconnect, so the attempt ladder (§6.1) does not restart. It also means connection drop must **not** dequeue immediately — let `hb:{user_id}` lapse on its own 30s TTL, giving a reconnecting client a window to resume seamlessly. The ghost reaper (§5) then handles anyone who genuinely left.

`409` is therefore reserved for genuinely inconsistent state: the lock exists but no matching queue entry does.

---

## 3. Redis Key Design

| Key | Type | Purpose | Notes |
|---|---|---|---|
| `queue:h3:7:{hex}` | ZSET | The pool. Score = join time, **member = `user_id`** | Score comes from Redis `TIME`, never the app server clock — multiple pooling instances would otherwise drift |
| `payload:{user_id}` | STRING | The queue payload JSON (§3.2). TTL = `join_lock_ttl` | Held beside the ZSET rather than inside it; see §3.3 |
| `mm:work` | ZSET | Registry of hexes needing a pass. Score = next-due timestamp | Replaces a global `active_hexes` SET, which becomes a hot key at scale |
| `searching:{user_id}` | STRING | Join lock. `SET NX EX 900` | Atomic — one operation, no check-then-act race |
| `hb:{user_id}` | STRING | Heartbeat. `EX 30` | Reaper evicts on expiry |
| `claim:{user_id}` | STRING | Pair claim. `SET NX EX 10` | Single-key, therefore always atomic even under Redis Cluster |
| `prompted:{user_id}` | STRING | Idempotency guard for the EXHAUSTED prompt. `SET NX EX 600` | Stops re-publishing every tick while the user decides |
| `maxk_seen:{user_id}` | STRING | Marks that the user has actually been evaluated at k=max. `EX 900` | Gates the EXHAUSTED prompt; see §6.1 |
| `notify:{user_id}` | Pub/Sub channel | Engine → pooling instance holding the SSE stream | Fire-and-forget; Kafka is the durable record |
| `session_expiry` | ZSET | Timer wheel. Score = due-at, member = session_id | Drives 48h forced reveal and 72h cleanup. **Rebuilt from Postgres on boot** — see below |
| `cooldown:{user_id}` | STRING | Cached `cooldown_until` | Write-through on rejection, not TTL-only |
| `delivered:{session_id}` | STRING | Marks a match already delivered over SSE | Lets the Notification Service skip a redundant push (§6.3). Short TTL; best-effort |

### 3.1 Durability: everything in Redis is reconstructible

**Redis runs without AOF.** Persistence in Redis is a server-wide setting — it cannot be scoped to individual keys — so rather than pay AOF's write cost on heartbeats and claims that do not need it, nothing durable is kept in Redis at all.

| Key | If lost | Recovery |
|---|---|---|
| `queue:h3:7:{hex}` | Searching users dropped | They are watching a spinner; they retry |
| `searching`, `hb`, `claim`, `prompted`, `maxk_seen` | Short TTLs, self-healing | None needed |
| `cooldown:{user_id}` | Cache miss | Write-through; Postgres is the truth |
| `mm:work` | Hexes unregistered | Repopulated by the next join |
| `session_expiry` | **Timers never fire** | **Rebuild on boot** (below) |

**The one exception.** `session_expiry` drives forced reveal at 48h and cleanup at 72h. Losing it silently strands sessions forever. On startup the service must rebuild it:

```sql
SELECT session_id, created_at FROM sessions WHERE status = 'ACTIVE';
```

then `ZADD session_expiry` at `created_at + forced_reveal_hours` and `+ session_cleanup_hours`. Idempotent — `ZADD` on an existing member just overwrites the score, so running it on every boot is safe.

**The overnight queue is not in Redis.** It is a Postgres table; see §15.

**On Redis Cluster (deferred).** Single node handles 100k+ ops/sec; build for that. If sharding ever happens, note that cross-slot multi-key ops fail — but §6's claim protocol needs no multi-key atomicity, so this stays a non-issue. The one exception is the empty-queue-delete race (§5), which needs `queue:h3:7:{hex}` and `mm:work` in the same slot. Hash-tag the hex when that day comes.

### 3.2 Queue Payload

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
  "hex": "871f0d48affffff",
  "joined_at": 1735689600,
  "seen": ["uuid", "uuid"],
  "vectors": {
    "music":       [...],
    "books":       [...],
    "cinema":      [...],
    "travel":      [...],
    "date_idea":   [...],
    "love_lang":   [...],
    "chat_own":    [...],
    "chat_pref":   [...]
  }
}
```

**`vectors` is an open map, not a fixed set of fields.** Categories will grow — subjective prompts like "your perfect date idea" or "how you express affection" are planned, and more will follow. Typing this as `map[string][]float64` means adding a category requires **no change to pooling and no change to the engine**: the gateway starts sending it, config gains a weight for it, and §7.2's normalization picks it up automatically. A fixed struct would force a coordinated redeploy of two services for every new prompt.

The authority on which categories count is the **weights config**, not the payload. A category present in the payload but absent from the weights map is ignored. A category in the weights map but absent from a user's payload is treated as missing data — which is exactly §7.2's `I_k = 0`.

- A `null` (or absent) vector means "user has no data for this category" and drives the dynamic weight normalization in §7.2.
- `seen` is **time-windowed + count-capped**: everyone from the last 90 days, capped at 50 most recent.
- `request_id` correlates logs across pooling → matching → session.
- `hex` is the user's home cell, needed for the center-hex-owns-the-claim rule (§6).
- `joined_at` duplicates the ZSET score deliberately: the engine reads payloads by `MGET` and would otherwise need a second `ZSCORE` per user to derive the attempt number (§6.1).

### Vector dimensionality is a hard constraint on profile creation

Subjective prompts are embedded by an LLM, and those embeddings are typically 1536-dimensional. **Raw embeddings must never enter the queue payload.** As JSON floats, one 1536-dim category costs roughly 20 KB per user; at `batch_cap_per_side = 500` a single hex's `MGET` would pull 10 MB, every 15 seconds. That destroys the zero-DB property this payload exists to provide.

**Rule: the payload carries reduced *match vectors*, not raw embeddings.** The User & Profile service keeps the full embedding in `pgvector` for any other use and derives a compact vector — target 64–128 dimensions — for matching. PCA fitted on the corpus, a trained projection, or int8 quantization all work; the choice belongs to profile creation.

Budget: at 128 dims a category costs ~1.7 KB. Eight categories plus `seen` and scalars lands near 15 KB per user, so a 500-user `MGET` moves ~7 MB. Keep an eye on it as categories grow; if it becomes a problem the next lever is a binary payload encoding rather than JSON.

**Why not a bloom filter for `seen`:** at n=50 it saves a few hundred bytes and costs exactness, deletability, and readability. Bloom filters win at 100k+ entries. Not here.

**Hard-reject list is separate and permanent.** If A explicitly rejected B post-reveal, that pair never re-forms. Small list, cheap to keep forever. The 50-entry rolling window only covers soft outcomes (expired, ghosted, never revealed).

---

### 3.3 Why the payload is not the ZSET member

The original design made the payload JSON itself the ZSET member. That works for writing but breaks two paths added later:

- **Leave** (§5) needs `ZREM`, which addresses members by exact bytes. Removing a user would require reproducing their JSON byte-for-byte — same field order, same float formatting. Any drift and the `ZREM` silently removes nothing.
- **Re-attach** (§2.2) needs the user's existing `joined_at` to preserve queue position. With the payload as the member, finding it means an O(n) scan of the ZSET per reconnect.

**Member is `user_id`; the payload lives in `payload:{user_id}`.**

| Operation | Payload-as-member | Split |
|---|---|---|
| Enqueue | `ZADD` json | `SET payload:{id}` + `ZADD` id |
| Leave | reproduce exact bytes | `ZREM key user_id` |
| Re-attach | O(n) scan | `ZSCORE` + `GET` |
| Engine gather | `ZRANGE` | `ZRANGE` then pipelined `MGET` |

Cost: one extra round trip per hex for the engine, negligible against a 15s tick. Gains: trivial removal, O(1) re-attach, a much smaller ZSET (so every `ZRANGE` is cheaper), and a payload that can be updated without `ZREM`+`ZADD` resetting the score and therefore the attempt ladder.

`payload:{user_id}` carries `join_lock_ttl` so an orphaned payload cannot outlive its queue entry.

## 4. Pooling Service HTTP Contract

### Endpoints

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/v1/pool/join` | Enqueue **and** open the SSE stream, in one request |
| POST | `/api/v1/pool/heartbeat` | Refresh `hb:{user_id}` |
| POST | `/api/v1/pool/overnight` | Enroll in the overnight batch, then close the stream |
| DELETE | `/api/v1/pool/leave` | Exit — identical before or after the prompt |
| GET | `/api/v1/pool/status` | Polling fallback when SSE is unavailable |
| GET | `/healthz` | Liveness probe |

**Join enqueues and streams in one request.** Splitting it into POST-then-GET leaves a window where the user is queued but nothing is subscribed to `notify:{user_id}`; a match landing in that gap publishes to zero subscribers and is lost, degrading to polling. One request closes the window and makes connection lifetime exactly equal queue lifetime — which is what makes disconnect a trustworthy liveness signal.

Cost: browser `EventSource` only issues GET, so a future web client needs `fetch` with a `ReadableStream` reader. Irrelevant for a native mobile client.

**There is no `/decision` endpoint.** "Exit" from the prompt is behaviourally identical to leaving — dequeue, `DEL searching`, close stream — so it reuses `/leave`. The only genuinely new action is overnight enrollment, which gets its own endpoint and no `choice` field.

**`/overnight` is guarded.** It is only valid after the prompt has fired; otherwise a user could call it at t=5s and skip the live search entirely. Require `prompted:{user_id}` to exist, else `409`. That key already exists as the §6.1 idempotency guard.

### Authentication

Pooling verifies the JWT itself. It does not trust the gateway for identity.

**`user_id` comes from the token's `sub` claim, never from the request body.** Reading it from the body would let any authenticated user enqueue as anyone by editing one field, making verification theatre. The body carries no `user_id`.

The gateway remains trusted for the *vectors* — it read them from Postgres under its own authority — but not for identity.

**RS256, not HS256.** A shared HMAC secret means every service that can verify a token can also mint one, so a leak anywhere is a full compromise. With RS256 the auth service signs using the private key and pooling holds only the public key: it can verify but never forge.

Middleware order: signature valid → `exp` not passed → `sub` present → stash `sub` in the Gin context.

### Implementation note: Gin's `required` and zero values

`binding:"required"` in Gin means **"not the zero value"**, not "field was present". For `Age int`, zero *is* the zero value, so `"age": 0` is rejected as missing. Harmless here — nobody is 0 years old — but a trap for any future field where zero is legitimate.

For such a field use a pointer (`*int`): `nil` then means absent and `0` means zero. The same applies to `bool`, where `false` is indistinguishable from unset under `required`.

### Join request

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
    "chat_own":  [0.3, 0.1],
    "chat_pref": [0.7, 0.2]
  }
}
```

Pooling strips `latitude`/`longitude` after deriving the hex, injects `user_id` from the token and `joined_at` from Redis `TIME`, and stores the result as the ZSET member (§3.2).

### Status codes

| Code | Meaning |
|---|---|
| `200` + `text/event-stream` | Queued, stream open |
| `400` | Malformed JSON or missing required field |
| `401` | Missing, expired, or invalid token |
| `409` | Lock held but no matching queue entry — inconsistent state (§2.2) |
| `422` | Latitude outside ±90 or longitude outside ±180 |
| `503` | Redis unreachable |

`422` is deliberately distinct from `400`: a malformed body is a client bug, out-of-range coordinates are a data bug, and the logs should tell them apart.

### SSE events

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

`queued` fires immediately so the client knows it is in. `ping` every ~20s stops proxies reaping an idle connection — SSE has no protocol-level keepalive (§5).

---

## 5. Pooling Service Behaviour

### Join
1. Gateway has already verified cooldown, no active session, and attached vectors.
2. `SET searching:{user_id} 1 NX EX 900`. **If it fails, this is a re-attach, not an error** — skip to step 6 and stream against the existing entry (§2.2).
3. `lat,lng → h3.LatLngToCell(res 7)`.
4. `ZADD queue:h3:7:{hex} <redis TIME> <payload>`.
5. `ZADD mm:work NX <now> <hex>`.
6. Open the SSE stream and `SUBSCRIBE notify:{user_id}` (§6.1). Hold both for the duration of the search.

### The held connection: SSE

The client holds a **Server-Sent Events** stream open for the duration of the search. `text/event-stream` over plain HTTP, served via Gin's `c.Stream()`.

**Why SSE over WebSocket.** The traffic is genuinely one-directional — the server pushes `MATCH` and `EXHAUSTED`; the client's replies (choose overnight, exit, heartbeat) are ordinary POSTs. SSE is plain HTTP, so it traverses proxies without upgrade negotiation, needs no third-party library, and reconnects automatically in browsers. WebSocket would add `gorilla/websocket` and a bidirectional frame loop to carry traffic that only flows one way.

**What SSE costs.** No protocol-level ping/pong, so liveness rides on an explicit `POST /pool/heartbeat` refreshing `hb:{user_id}` (§3), plus TCP disconnect detection via the request context. Also: SSE over HTTP/1.1 counts against the browser's ~6-connections-per-origin cap. Irrelevant for a native mobile client, worth knowing if a web client is ever built.

### Why a held connection and not a webhook
A webhook is server→server. The client is a mobile app behind carrier NAT — you cannot originate a connection to it. The held connection solves three problems at once: it delivers the widen/overnight prompt, it delivers the match result instantly, and **disconnect is the liveness signal**, so it doubles as the heartbeat.

Fallback for clients that can't hold one: `GET /pool/status` polling at 2s plus an explicit `hb` ping.

### Leave
`DELETE /pool/leave` → `ZREM` from the hex queue, `DEL searching:{user_id}`, `DEL hb:{user_id}`. This is the *explicit* exit and is immediate.

**A dropped connection is not a leave.** Per §2.2, closing the stream does not dequeue — `hb:{user_id}` is left to expire on its own 30s TTL so a reconnecting client can resume its queue position. The ghost reaper below collects anyone who does not come back.

### Ghost reaping
A background goroutine sweeps for queue members whose `hb:{user_id}` has expired and removes them. With async chat this is a quality issue rather than a correctness one — a matched-but-absent user now just leaves a message in an inbox — but it still wastes a match slot, so keep it.

### Empty-queue race
When a worker finds a hex empty and `ZREM`s it from `mm:work`, a concurrent join could land between the check and the removal, orphaning that user forever. **The emptiness check and the `ZREM` must be one Lua script.**

---

## 6. Matching Engine Loop

Per tick, per worker:

1. **Lease work.** Lua: `ZRANGEBYSCORE mm:work -inf now LIMIT 0 1`, then `ZADD XX <now + lease>` on the same member. Single key, atomic, cluster-safe. A dead worker's lease simply expires and another picks the hex up — this is what makes workers interchangeable and rules out region pinning (which would create hot spots and a manual rebalancing problem on every deploy).
2. **Gather.** Read the center hex plus its k-ring, where each user's permitted k is a function of their own wait time (§8). Reads are non-atomic and may be slightly stale — that's fine, staleness costs a wasted comparison, not correctness.
3. **Cap.** Take the **oldest N per side** via `ZRANGE 0 N`. Default N = 500. The timestamp score gives fairness for free; anyone deferred is by definition newer than everyone processed.
4. **Filter.** Drop pairs failing gender/target, mutual age range, `seen` list, or permanent hard-reject.
5. **Score.** Build the matrix (§7). 500×500 ≈ 250k comparisons ≈ 25ms in Go — comfortable inside a 15s budget with room for many hexes per worker.
6. **Solve.** Greedy descending (§7.4).
7. **Claim.** For each chosen pair: `SET claim:{A} <worker> NX EX 10`, then the same for B. If B fails, `DEL claim:{A}` and skip the pair.
8. **Commit.** `ZREM` both from their live queues, `DEL searching:{...}`, `DEL prompted:{...}`, `DEL maxk_seen:{...}`, emit `session-created` to Kafka, push the result down both held SSE connections via `PUBLISH notify:{user_id}`. Overnight-queue eviction is handled downstream by Spring Boot's `session-created` consumer (§15) — the engine holds no Postgres connection.
9. **Reschedule.** `ZADD mm:work` at `now + tick`, or Lua-guarded `ZREM` if the queue is empty.

### Center-hex-owns-the-claim
When processing center hex X, a worker may only *claim* users whose home hex is X. Ring users are candidates but never claimants. Without this, pair (A,B) gets evaluated from both A's and B's center — duplicate CPU and unnecessary claim contention. With it, every user is owned by exactly one center.

### Why claim-based instead of atomic reads
Making the *read* atomic across hexes is impossible under Redis Cluster (cross-slot) and unnecessary. Making the *claim* atomic is trivial (single key) and sufficient. This is the design decision that dissolves the entire geographic-vs-hash-partitioning tension.

---

## 6.1 Engine → Client Notification Path

**The problem.** The engine is a separate process on a separate machine. The client's held connection lives on whichever *pooling* instance the load balancer happened to pick. The engine cannot write to it directly.

**The path:**

```
Pooling, on join:
    ps.Subscribe(notify:{user_id})        ← shared PubSub, see below

Engine, on commit:
    PUBLISH  notify:{user_id}  {"type":"MATCH","session_id":"..."}

Engine, on attempt 6 exhausted with no match:
    SET prompted:{user_id} 1 NX EX 600     ← idempotency guard
    if NX succeeded:
        PUBLISH notify:{user_id}  {"type":"EXHAUSTED"}

Pooling, on message:
    route by user_id → that user's SSE stream
    MATCH:      close connection, DEL searching:{user_id}
    EXHAUSTED:  keep connection open, await the user's choice
```

**One PubSub connection per instance, not per user.** A Redis connection in subscribe mode cannot serve normal commands, so every `Subscribe()` call allocates a dedicated TCP connection. Subscribing per searching user would mean 10,000 connections at 10,000 concurrent searchers — and `maxclients` defaults to 10,000. The service would fail precisely when it started succeeding.

Instead each pooling instance opens **one** `PubSub` at startup and adds or removes channels on it as users join and leave. A single PubSub holds thousands of channel subscriptions over one connection. Messages arrive on one Go channel and an in-process registry (`map[userID]chan`) routes each to the right SSE stream.

Per-user channels are kept rather than one broadcast channel so Redis does the filtering — an instance is never woken for a user it does not hold.

### 6.2 Two delivery paths: SSE for the present user, push for the absent one

Pub/Sub reaches a user who is **holding a stream right now**. Most notifications in this system reach users who are not:

| Trigger | Recipient state | Channel |
|---|---|---|
| Live match formed | watching a spinner | SSE |
| Search exhausted | watching a spinner | SSE |
| Overnight match at 4 AM (§15) | asleep, no connection | push |
| New message in an async session | not in the app | push |
| Reveal became available | may be anywhere | push |
| "Profile reveals in 4 hours" (t+44h, §9) | may be anywhere | push |
| Session expiring / ghost threshold crossed | not in the app | push |

A **Notification Service** owns the push path: a separate deployable outside this repo, consuming Kafka and talking to FCM/APNs. It is not a change to the engine — the engine already emits `session-created`, and this is simply another consumer.

**One topic, multiple consumer groups.** The Chat Service and the Notification Service both subscribe to `session-created` with different `group.id` values; each receives its own copy with its own offsets. The engine does not need a second topic and must not know who its consumers are.

**Why Kafka does not replace Pub/Sub for the SSE nudge.** The engine cannot know which pooling instance holds a given stream, and needs to reach that specific process in well under a second. Kafka would require every ephemeral pooling instance to run its own consumer group — churning group membership on every autoscale, and committing offsets for a subscription that is meaningless after restart — to carry a message whose value expires in 200ms. Pub/Sub's fire-and-forget nature is correct here precisely because Kafka `session-created` is already the durable record behind it.

### 6.3 Suppressing the double notification

A user in the app receives the match over SSE and would then receive a push for the same event — which reads as a bug.

**Marker:** after a successful SSE write, pooling sets `delivered:{session_id}` with a short TTL. The Notification Service consumes `session-created` after a small delay (a few seconds) and skips any session already marked delivered.

Costs one `SET` on the fast path and one `EXISTS` on the slow one. Relying on the mobile OS to suppress foreground notifications is not portable across Android and iOS, so the suppression is done server-side.

The marker is best-effort like everything else in Redis (§3.1): if it is lost the user sees a redundant notification, which is a cosmetic failure rather than a correctness one.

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

Lease expiry and re-pickup are *normal* events in this design (§6), not exceptional ones. A stored counter makes the engine non-idempotent against its own ordinary failure mode.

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

## 7. Scoring

### 7.1 Hard filters
Gender/target compatibility · mutual age range · `seen` (90d / 50) · permanent hard-reject list · claim state.

### 7.2 Dynamic weight normalization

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

### 7.3 Distance penalty

Distance is a real cost to the user, so a distant candidate must be *better* to be worth taking. The penalty is applied per candidate, based on which ring that candidate was found in relative to the center hex being processed:

```
effective_score(A,B) = raw_score(A,B) − distance_penalty[ring_of(B)]

distance_penalty:  k=0 → 0.00   (same hex,   ~0–1.2 km)
                   k=1 → 0.05   (adjacent,   ~1.2–3.5 km)
                   k=2 → 0.10   (two rings,  ~3.5–6 km)
```

Both the greedy sort (§7.4) and the score floor (§8) operate on the **effective** score, never the raw one.

Worked example, attempt 3 (floor 0.60):

| Candidate | Ring | Raw | Effective | Passes floor |
|---|---|---|---|---|
| X | k=1 | 0.70 | 0.65 | yes |
| Y | k=0 | 0.62 | 0.62 | yes |
| Z | k=1 | 0.63 | 0.58 | no |

Greedy takes X — better even after paying the distance cost. Z looked acceptable on raw score but isn't worth 3 km.

**Why a penalty rather than a floor that rises when the ring widens.** An oscillating floor can only cut the bottom off a list greedy has already sorted; it cannot change the ordering, so it never actually prefers a near match over a far one. It also judges the whole batch by a single number, so a good nearby candidate gets rejected simply because a strict pass happened to be scheduled — and forms anyway 15 seconds later. The penalty is per-candidate, changes the sort order, and never delays a match that already qualified.

Store the raw score alongside the effective one in match records. Tuning the penalty later requires knowing what the unpenalized score was.

### 7.4 Greedy descending

Sort all surviving pairs by score descending; walk the list; take any pair where both users are still unclaimed.

O(N² log N), typically within 5–10% of optimal. True Hungarian is O(N³) — at N=1000 that's ~10⁹ ops, which does not fit a 15s tick across many hexes. Revisit only if measurement shows a real quality gap.

---

## 8. Timing & Thresholds

Batch tick: **15 seconds**. Two attempts per k-ring level.

| Attempt | Wall clock | Ring | Approx reach | Score floor |
|---|---|---|---|---|
| 1 | 0–15s | k=0 | ~1.2 km | 0.75 |
| 2 | 15–30s | k=0 | ~1.2 km | 0.65 |
| 3 | 30–45s | k=1 | ~3–4 km | 0.60 |
| 4 | 45–60s | k=1 | ~3–4 km | 0.50 |
| 5 | 60–75s | k=2 | ~6 km | 0.45 |
| 6 | 75–90s | k=2 | ~6 km | 0.35 |

Floors are compared against the **effective** score (§7.3), i.e. after the distance penalty. They decrease monotonically — nothing that qualified at attempt N is ever disqualified at attempt N+1. Reluctance to travel is expressed by the distance penalty, not by raising the floor back up when the ring widens.

**All six attempts run automatically.** The engine exhausts every ring at every floor without asking the user anything.

**The prompt fires on an event, not a clock.** It is sent when the engine completes attempt 6 (second pass at k=2) without forming a match — not when the wall clock reads 90s. These diverge: a slow worker, an expired lease that got re-picked up, or a contended hex can push attempt 6 past 90s. Firing on the clock would prompt the user before the engine had actually finished trying.

Consequence: **pooling cannot own this timer.** Only the engine knows when a user's last attempt completed. See §6.1.

The prompt offers two options: **join the overnight queue**, or **exit**. There is no third "search wider" option, because by this point there is nothing wider left to try at this resolution — the engine has already done everything it can.

This is a simplification of the original three-option design. The old ladder needed a prompt mid-way because widening meant physically moving the user between resolution queues, which was a decision with a cost. Under k-ring expansion, widening is free and invisible, so the only real decision left is the one the user actually has to make: wait until morning, or give up.

**While the user decides, they stay in the queue** and the engine keeps evaluating them at k=2 / floor 0.35. It costs nothing, and a match arriving mid-dialog is free upside. The prompt must therefore be idempotent — see §6.1.

### Symmetry rule
A pair may only form if **both** users' current k covers the distance between them. Otherwise an impatient user at k=2 gets matched to someone 6 km away who has waited 10 seconds and hasn't agreed to that reach.

### Why a decaying floor rather than no floor
One-session-at-a-time makes every match expensive — a bad pairing locks both users out for up to 72 hours. A user who waits for the overnight batch (city-wide, much deeper pool) is better served than one paired at 0.15 who burns two days on it. Below the k=2 floor, users go to overnight rather than being force-paired.

**Pentagons:** 12 cells per resolution are pentagons where `gridDisk` returns fewer neighbours. Almost all sit in ocean by design. Handle the shorter return gracefully; don't crash.

---

## 9. Session Lifecycle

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

**Anchor.** The threshold is measured from the *partner's* last message. If the partner has never sent one, it is measured from **session creation** — otherwise a session where nobody has spoken has no anchor at all and the rule is undefined. This case is common for overnight matches, which are created while both users are asleep (§15).

Once crossed, the waiting user gets a **leave now** button. Tapping it ends the session **immediately** — no additional waiting period. The silent party takes the ghost penalty; the leaver takes none and may requeue instantly.

**Tie-break:** the deletion request is only permitted if the requester's own last message is **more recent** than the other party's. Without this, whoever opens the app first after mutual silence gets to declare the other the ghost — and filing first becomes a strategy.

**Zero-message exception.** If neither party has ever sent a message, the tie-break has nothing to compare and the rule is undefined. In that case either user may end the session once the threshold has passed, and **neither is penalized** — silence by both parties from the outset is a mutual non-start, not a ghosting. It increments `ghost_count` for neither.

---

## 10. Penalty Table

**Cooldowns apply only to the party who caused the exit.** A user who is rejected, or who is left by a ghost, pays nothing and may requeue immediately.

| Event | Who pays | Cooldown | Notes |
|---|---|---|---|
| Explicit reject, early | rejecter only | 24h | Default |
| Explicit reject, ≥25 messages **AND** ≥2h elapsed | nobody | none | Both conditions required |
| Explicit reject, ≥24h elapsed | nobody | none | Time alone is sufficient here |
| Leave without rejecting | ghost only | ghost path | Governed by §9 thresholds |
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

## 11. Cache Coherency

`cooldown:{user_id}` must be **write-through**, not TTL-only. The cooldown is written by the Kafka rejection consumer; if the cache only expires lazily, a user who just rejected someone can requeue until the TTL lapses. The rejection handler writes Postgres *and* the cache in the same unit of work.

---

## 12. Configuration

Nothing numeric is a constant. All of the following are config:

`h3_resolution` · `batch_tick_seconds` · `attempts_per_k` · `max_k` · `score_floors[attempt]` · `distance_penalty[k]` · `batch_cap_per_side` · `heartbeat_ttl` · `join_lock_ttl` · `claim_ttl` · `work_lease_ttl` · `shutdown_drain_seconds` · `sse_ping_seconds` · `delivered_marker_ttl` · `seen_window_days` · `seen_max_entries` · `silence_threshold_low` / `_high` · `engagement_message_threshold` · `reveal_message_threshold` · `forced_reveal_hours` · `session_cleanup_hours` · `free_exit_hours` · `free_reject_min_messages` / `_min_hours` · `cooldown_hours` · `ghost_escalation[]` · `overnight_batch_hour` · `overnight_resolution` · `overnight_grace_hours`

## 13. Metrics (build these on day one)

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

## 14. Deferred to v2

LLM profile builder (FastAPI) · ML catfish verification (stub returns `true` in v1) · NLP moderation service · Redis Cluster + hash tags · Hungarian solver · bloom filters · demographic bucketing in the queue key · chronic-ghost throttling beyond the escalation ladder

**Demographic bucketing** (`queue:h3:7:{hex}:{gender}:{target}`) was explicitly considered and rejected for v1: it fragments sparse hexes — a village with 6 searchers splits into 4 near-empty queues — and gets awkward beyond binary orientation models. The batch cap plus an in-memory hard filter is sufficient at this scale. Noted here because key formats are painful to migrate.

---

## 15. Overnight Batch — Interface Decided, Internals Deferred

The batch's *own* algorithm is out of scope here. Its interface with the live matchmaking path is decided below and is binding.

- Stored in **Postgres**, not Redis (§3.1). Durability is required — the enrollment survives 8 hours and at least one deploy.
- Runs at ~4 AM, city-wide pool, coarse resolution (res 5).
- Wants a **different algorithm**: with the whole city in memory and no latency pressure, global max-weight matching is affordable and materially better than greedy.
- Location is up to 8 hours stale. **Decision: accept it, do not re-confirm.** Re-confirming would require waking the client at 4 AM, which defeats the purpose of an overnight batch. At res 5 the cell is large enough that overnight drift is mostly absorbed, and the alternative — dropping anyone whose location is stale — would empty the batch entirely.
- Delivery is straightforward now that chat is async — create the session, fire a push notification. (This was the blocking objection under the old synchronous design.)

### Storage: a Postgres table, not a Redis queue

```sql
CREATE TABLE overnight_queue (
    user_id     UUID PRIMARY KEY REFERENCES users(user_id),
    h3_res5     VARCHAR(16) NOT NULL,
    enrolled_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX ON overnight_queue (h3_res5);
```

**No vectors in the row.** The live queue carries a self-contained payload because the engine runs every 15 seconds and cannot afford a database round trip. The overnight batch runs once a day and is *already* querying Postgres to re-validate eligibility — so it joins `user_vectors` for free. Three columns instead of a 4 KB blob per user.

This also collapses the re-validation below into a single query rather than "read N entries from Redis, then look up N users in Postgres."

**Enrollment path.** The pooling service handles the user's prompt response but holds no Postgres connection — it stays Redis-only. It emits a Kafka `overnight-enrolled` event; Spring Boot, which already owns Postgres, performs the insert. Enrollment is not latency-sensitive.

### The session slot is consumed at creation

An overnight match occupies the user's single session slot the moment it is created at 4 AM, not when they first open it. Three consequences follow, and all three need handling:

**1. The batch must re-validate eligibility at execution, not trust the queue entry.** A user who joined the overnight queue at 11 PM may, in the intervening five hours, have found a live match, rejected someone and acquired a cooldown, or updated their profile. The queue payload is stale by definition. Before pairing anyone, the batch re-checks: no active session, no active cooldown, still verified. Anyone failing is dropped from the batch.

**2. A live match removes the user from the overnight queue.** If someone opts into overnight at 11 PM, tries a live search again at 1 AM, and matches — their overnight entry has to go. Otherwise the 4 AM batch either pairs them into a second session (violating one-at-a-time) or wastes a slot discovering they're ineligible.

**Rule:** the live engine cannot delete a Postgres row (it holds no DB connection). Instead, eviction rides the existing `session-created` Kafka event: Spring Boot's consumer, which already handles that event, issues `DELETE FROM overnight_queue WHERE user_id IN (a, b)`. Unconditional — a no-op if they were never enrolled.

The 4 AM re-validation in point 1 is the backstop. Even if the delete is late or lost, the batch re-checks for an active session and drops them anyway. The delete is an optimization; the re-validation is the correctness guarantee.

**3. Ghost penalties need a grace period.** Both users are asleep at 4 AM. Under the §9 anchor rule, the silence threshold runs from session creation, so by 8 AM a zero-message session is four hours past the 30-minute mark — either user could end it and, under the normal rule, the other would be penalized for not having opened the app at 4:30 AM. That is obviously wrong.

Overnight sessions therefore get a **grace window: creation + 6h.** No ghost penalty applies before it. Ending the session inside the window is a mutual non-start — no cooldown for either party, no `ghost_count` increment. After it, normal §9 rules apply.

Chosen over "10 AM local" because it needs no timezone handling. The batch would otherwise have to know each user's local offset, store it, and cope with a pair spanning two zones — for a boundary that is arbitrary either way. Creation + 6h is a single timestamp comparison and puts the window's end at 10 AM anyway for a 4 AM batch.

**Also note:** the 48h forced-reveal and 72h cleanup clocks both start at 4 AM, not at first open. A user who opens the session at 8 AM has already burned four hours of both. Acceptable, but it means the effective decision window is shorter than it looks for overnight matches.

---

## 16. Design Status

**Frozen.** Every decision blocking the Spatial Pooling Service and Matching Engine is made.

Base weights `w_k` and per-category vector dimensionality are owned by profile creation and the matching engine. Pooling treats vectors as opaque — it unmarshals into `[]float64`, never inspects them, and re-marshals into Redis. Neither blocks this service.

**Two honest caveats:**

*Every number in §7.3 and §8 is a guess.* The ladder timings, the score floors, the distance penalties — none are grounded in data, because there is none yet. They are reasonable starting points and should be expected to move once §13's metrics have something in them. This is why they are config, not constants.

*The riskiest decision is one-session-at-a-time.* It makes session lifecycle the throughput ceiling for the whole product. If it proves too punishing in practice, the fallback is already sketched: **one blind session, unlimited revealed ones.** That changes only the gateway's join-time validation — pooling and the engine are untouched.

---

## Appendix A — Decision Register

Every architectural decision made for this subsystem, with the alternative it displaced. Rationale lives in the referenced section.

### Storage & topology

| # | Decision | Rejected | § |
|---|---|---|---|
| 1 | Redis as the shared store; keys derived as `f(lat,lng) → h3 → key` | In-process hashmap — would make pooling stateful and invisible to the engine | 2 |
| 2 | Pooling and engine as separate deployables sharing only Redis | Merged stateful matchmaker — faster, but needs consistent-hash sharding and loses the queue on restart | 2 |
| 3 | Pooling holds **no** Postgres connection | Direct DB reads — would break the zero-DB property the engine depends on | 2.1 |
| 4 | Redis runs **without AOF**; all Redis state is reconstructible | AOF on everything (write cost on ephemeral keys); two Redis instances (double the ops) | 3.1 |
| 5 | `session_expiry` rebuilt from Postgres on boot | Durable Redis — it is the one key whose loss is not self-healing | 3.1 |
| 6 | Overnight queue is a Postgres table, not a Redis ZSET | Redis — the 4 AM batch already queries Postgres to re-validate, so a join is free and the row drops from ~4 KB to 3 columns | 15 |
| 7 | Redis Cluster deferred; hash-tag noted as the escape hatch | Sharding now — a single node does 100k+ ops/sec | 3 |

### Keys & payload

| # | Decision | Rejected | § |
|---|---|---|---|
| 8 | Self-contained JSON payload in the ZSET member | User ID only — would force a DB lookup per candidate | 3.2 |
| 9 | `seen` = last 50 within 90 days, raw 16-byte UUIDs | Bloom filter — saves a few hundred bytes at n=50, costs exactness and deletability | 3.2 |
| 10 | Permanent hard-reject list, separate from the rolling window | One combined list — explicit post-reveal rejections must never re-form | 3.2 |
| 11 | `mm:work` as a ZSET work queue scored by next-due | Global `active_hexes` SET — becomes a hot key at scale | 3 |
| 12 | Score from Redis `TIME`, never the app clock | App-server clock — multiple pooling instances drift | 3 |
| 13 | No demographic bucketing in the key | `...:{gender}:{target}` — fragments sparse hexes and resists non-binary models | 14 |

### HTTP surface

| # | Decision | Rejected | § |
|---|---|---|---|
| 14 | SSE for the held connection | WebSocket — bidirectional framing for one-directional traffic | 5 |
| 15 | `/join` enqueues and streams in one request | POST-then-GET — leaves a window where a match publishes to no subscriber | 4 |
| 16 | `/join` is idempotent; re-attach preserves `joined_at` | 409 on double join — a reconnect is not an error, and resetting position restarts the ladder | 2.2 |
| 17 | Connection drop does **not** dequeue; `hb` TTL decides | Immediate dequeue — a rolling deploy would drop every searcher | 2.2 |
| 18 | Drain window on SIGTERM, readiness fails first | Hard kill — same problem as above | 2.2 |
| 19 | No `/decision` endpoint; "exit" reuses `/leave` | A `choice` field — exit is behaviourally identical to leaving | 4 |
| 20 | `/overnight` gated on `prompted:{user_id}` | Ungated — a user could skip the live search entirely | 4 |
| 21 | RS256 verified in-service; `user_id` from `sub`, never the body | Trusting the gateway; HS256; body-supplied ID — each lets a caller act as anyone | 4 |

### Matching

| # | Decision | Rejected | § |
|---|---|---|---|
| 22 | H3 resolution 7 start | Resolution 8 (~0.7 km²) — a neighbourhood, not a dating radius | 1 |
| 23 | k-ring expansion at fixed resolution | Parent roll-up — parents don't cleanly contain children, expansion isn't radial, and promoted users stop meeting newcomers in their own cell | 1 |
| 24 | Batch every 15s, greedy descending | Continuous first-pair-above-threshold — strands users a batch view would have paired better | 1 |
| 25 | Greedy descending solver | Hungarian O(N³) — ~10⁹ ops at N=1000 doesn't fit the tick | 7.4 |
| 26 | Oldest N=500 per side per tick | Random or newest-first — the ZSET score gives fairness for free | 6 |
| 27 | Leased work items, no region pinning | Region-pinned workers — hot spots plus manual rebalancing every deploy | 6 |
| 28 | Center hex owns the claim | Evaluate from both centers — duplicate CPU and claim contention | 6 |
| 29 | Atomic **claim**, non-atomic reads | Atomic cross-hex reads — impossible under Cluster and unnecessary | 6 |
| 30 | Attempt derived from ZSET score | Stored `INCR` counter — double-increments on lease expiry and retry, which are normal events here | 6.1 |
| 31 | `maxk_seen` flag gates the EXHAUSTED prompt | Pure derivation — under load a user can pass attempt 6 without ever being tried at k=2 | 6.1 |
| 32 | Per-candidate distance penalty (0.00/0.05/0.10) | Oscillating floor — can only truncate a sorted list, never reorder it | 7.3 |
| 33 | Monotone decreasing floors | Rising floor on ring widen — delays matches that already qualified | 8 |
| 34 | Symmetry rule: both users' k must cover the distance | One-sided — pairs an impatient user with someone who hasn't agreed to the reach | 8 |
| 35 | Prompt fires on engine event, not wall clock | Timer in pooling — pooling cannot know when attempt 6 completed | 8 |
| 36 | Redis Pub/Sub for engine → client nudge | Direct write — the engine is a different process from the one holding the stream | 6.1 |
| 37 | Empty-queue check and `ZREM` in one Lua script | Two commands — a concurrent join orphans that user forever | 5 |

### Product rules that constrain matchmaking

| # | Decision | Rejected | § |
|---|---|---|---|
| 38 | Asynchronous sessions | Synchronous chat — required both users live and broke overnight delivery | 1 |
| 39 | One session at a time, blocking | Multiple concurrent — dilutes the rejection penalty | 9 |
| 40 | Server-side cooldown, write-through cache | Client-enforced — a greyed-out button is not enforcement | 1, 11 |
| 41 | Cooldown falls on the causer only | Both parties — punishes someone for a decision they didn't make | 10 |
| 42 | Free reject at (25 msgs **AND** 2h) **OR** 24h | Message count alone — 13 junk messages would buy a free exit | 10 |
| 43 | Ghost ladder 24h / 48h / 72h in a 30-day window | Flat penalty — silence must never be cheaper than honesty | 10 |
| 44 | Silence anchors to session creation when no messages exist | Anchor to last message — undefined for zero-message sessions | 9 |
| 45 | Zero-message sessions penalize nobody | Tie-break by last message — nothing to compare | 9 |
| 46 | Overnight slot consumed at creation | Consumed at first open — leaves the slot ambiguous for hours | 15 |
| 47 | Overnight grace window = creation + 6h | 10 AM local — needs per-user timezones and breaks on cross-zone pairs | 15 |
| 48 | Overnight location staleness accepted | Re-confirm — would require waking the client at 4 AM | 15 |
| 49 | Batch re-validates eligibility at 4 AM | Trust the queue entry — it is 5+ hours stale by execution | 15 |
| 50 | Overnight eviction via the `session-created` consumer | `ZREM` in the engine — the engine holds no Postgres connection | 15 |

### Register additions

| # | Decision | Rejected | § |
|---|---|---|---|
| 51 | ZSET member is `user_id`; payload in `payload:{user_id}` | Payload as member — `ZREM` needs exact bytes, and re-attach becomes an O(n) scan | 3.3 |
| 52 | `vectors` typed as an open `map[string][]float64` | Fixed struct — every new prompt category would force a coordinated redeploy of pooling and the engine | 3.2 |
| 53 | Payload carries reduced match vectors (64–128 dims), never raw embeddings | Raw 1536-dim embeddings — ~20 KB per category per user destroys the zero-DB `MGET` | 3.2 |
| 54 | Kafka, not RabbitMQ | RabbitMQ deletes on ack, so `session-created` could not serve as the durable record behind Pub/Sub, and the telemetry stream wants a replayable log | 2.1 |
| 55 | One shared `PubSub` per pooling instance, channels added/removed per user | `Subscribe()` per user — each allocates a dedicated connection; 10k searchers would exhaust `maxclients` | 6.1 |
| 56 | Notification Service as a separate Kafka consumer group on `session-created` | A second topic — the engine would have to know its consumers | 6.2 |
| 57 | SSE for present users, push for absent ones; never one replacing the other | Kafka for the SSE nudge — a consumer group per ephemeral instance to carry a message that expires in 200ms | 6.2 |
| 58 | `delivered:{session_id}` marker suppresses the redundant push | Client-side/OS suppression — not portable across Android and iOS | 6.3 |
