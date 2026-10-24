# Matchmaking Subsystem — Frozen Design v1.0

**Project:** Blind Dating App
**Scope:** Spatial Pooling Service, Matching Engine, and the session/penalty rules that constrain them
**Status:** FROZEN. Every decision required to implement v1.0 is made.
**Repo:** `blind-dating-app/matchmaking/`
**Module:** `github.com/Anvesh-2095/blind-dating-app/matchmaking`

This document is implementation-complete. A developer can build v1.0 from this file alone.

## Amendments since freeze

Frozen means changes are deliberate and logged, not that the document never moves.

| Date | Change | Sections |
|---|---|---|
| 2026-09-12 | `models.Vectors` confirmed as the open map. The implementation had drifted to a fixed struct, contradicting decision #52; the struct's performance and type-safety arguments are now answered in-doc rather than left implicit. | 3.3 |
| 2026-09-12 | Added the `affection` category ("your way of showing love") alongside the existing `date_idea`. Seven categories; `CATEGORY_WEIGHTS` redistributed. | 3.3, 11.2, reg. #59 |
| 2026-09-12 | Stated the orthogonal-vector rule explicitly: shared-but-orthogonal stays in the denominator. Previously only in `02_MATCHMAKING_ALGORITHM_DESIGN.md` §6.3. | 6.2 |
| 2026-09-22 | **Overnight enrollment carries the res-7 hex, not a res-5 cell.** Pooling cannot derive res 5 (payload strips lat/lng; H3 parents do not contain children). Partitioning the overnight pool by parent cell would reintroduce the boundary-stranding that ruled out roll-up. The batch expands k-rings from res 7 instead. Surfaced while implementing T6. | 14.1, reg. #60 |
| 2026-09-22 | **New key `matched:{user_id}` → `session_id`.** Without it `GET /pool/status` could never return "matched" — commit clears the queue entry, so a matched user was indistinguishable from one who never joined. §5.1 justifies fire-and-forget Pub/Sub on the polling fallback finding the session; this is what makes that true. | 3, 3.1, 5 step 8, 11.1, reg. #61 |

---

## Contents

1. [What Changed From the Original Spec](#1-what-changed-from-the-original-spec)
2. [Service Topology](#2-service-topology)
3. [Redis Key Design](#3-redis-key-design)
4. [Pooling Service Behaviour](#4-pooling-service-behaviour)
5. [Matching Engine Loop](#5-matching-engine-loop)
6. [Notification Path](#51-notification-path)
7. [Scoring](#6-scoring)
8. [Timing & Thresholds](#7-timing--thresholds)
9. [Session Lifecycle](#8-session-lifecycle)
10. [Penalty Table](#9-penalty-table)
11. [Cache Coherency](#10-cache-coherency)
12. [Configuration](#11-configuration)
13. [Metrics](#12-metrics)
14. [Deferred to v2](#13-deferred-to-v2)
15. [Overnight Batch Interface](#14-overnight-batch-interface)
16. [Design Status](#15-design-status)
17. [Appendix A — Decision Register](#appendix-a--decision-register)

---

# 1. What Changed From the Original Spec

Every deviation from the initial plan. Anyone working from the old `Technical Specification — Real-Time Blind Matchmaking Platform` must read this section first.

| # | Original | Now | Why |
|---|---|---|---|
| 1 | Start at H3 resolution 8 (~0.7 km²) | Start at **resolution 7** (~5.2 km², ~1.2 km edge) | Res 8 is a neighbourhood. People will travel 3–5 km for a date. At res 8 nearly every hex is empty, so escalation becomes the primary path rather than the fallback — a sign the base case is wrong. |
| 2 | Hierarchical roll-up to parent hex | **k-ring expansion** at fixed res 7 | Three independent reasons, any one sufficient. (a) Hexagons cannot tile hexagons, so H3 parents do not cleanly contain children. (b) Roll-up expands toward an arbitrary parent centroid rather than radially around the user — a user near a cell edge gets expanded *away* from their nearest neighbours. (c) **It strands pairs:** a user promoted to the parent stops being compared against newcomers in their own cell, which is the worst possible failure in exactly the sparse conditions escalation exists for. |
| 3 | Cooldown enforced client-side | **Server-side**, cached read at the gateway | A greyed-out button is not enforcement. Anyone with curl bypasses the core product mechanic. |
| 4 | Synchronous chat, both users live | **Asynchronous sessions**, Instagram-style | Removes the "both online now" constraint entirely. Also unblocks overnight delivery, which was impossible under the synchronous design. |
| 5 | Greedy first-pair-above-threshold, continuous loop | **Batch every 15s, greedy descending** | Continuous greedy pairs A–B at 0.72 and strands C at 0.4, when A–C 0.68 + B–D 0.71 was available and better for everyone. A batch sees all candidates at once. Affordable only because async chat removed the latency constraint. |
| 6 | Client sends H3 index | Client sends **lat/lng**; server derives the hex | Client-supplied hex is spoofable (curl a Manhattan cell, match globally), couples the app to a library version and resolution choice, and removes the pooling service's reason to exist. |
| 7 | Elo rating | Removed; replaced by dual-sided chat-style similarity | Decided upstream — the product is about conversational compatibility, not ranking. |
| 8 | Payload JSON is the ZSET member | Member is **`user_id`**; payload in `payload:{user_id}` | `ZREM` addresses members by exact bytes, so leave would require reproducing JSON byte-for-byte. Re-attach would be an O(n) scan. See §3.3. |
| 9 | Fixed vector fields (music, books, travel, chat) | **Open map** `map[string][]float64` | Categories will grow — subjective prompts like "perfect date idea" are planned. A fixed struct forces a coordinated redeploy of two services for every new prompt. |
| 10 | Cooldown on **both** users when either rejects | **Rejecter only** | Penalising someone for a decision they did not make was punishing the wrong person. With ghosting separately and progressively penalised, there is no longer a case for it. |
| 11 | Reveal at 25 messages only | 25 messages **or forced at 48h** | Async chat means a pair can sit at 12 messages indefinitely, never revealing, never rejecting, both slots locked. Every session now has a bounded path to resolution. |
| 12 | Overnight queue in Redis | **Postgres table** | Redis persistence is server-wide and cannot be scoped per key, so a durable overnight queue would force AOF on heartbeats and claims that need none. And the 4 AM batch already queries Postgres to re-validate eligibility — a join is free, and the row drops from ~4 KB to three columns. |
| 13 | `SUBSCRIBE notify:{user_id}` per user | **One shared PubSub per instance** | Each `Subscribe()` call allocates a dedicated TCP connection; 10,000 searchers would exhaust the default `maxclients` of 10,000. |
| 14 | 409 on double join | **Idempotent re-attach** | `SET searching NX` failing means a double tap or a reconnect. Neither is an error, and 409 would reset queue position and restart the attempt ladder on every reconnect. |
| 15 | (not addressed) | **Drain on SIGTERM** | Connection drop is the liveness signal, so a rolling deploy would silently dequeue every user mid-search. |
| 16 | (not addressed) | **Notification Service** on Kafka | Overnight matches, new messages, and the 44h reveal warning all reach users with no held connection. §5.1 had no owner for push. |

---

# 2. Service Topology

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

**Statelessness.** Both services derive every Redis key as a pure function of input: `f(lat,lng) → h3 → key`. No shared memory, no leader election, no coordination. Any instance handles any request; any worker handles any hex. Killing an instance loses only its held connections, and those reconnect.

## 2.1 Technology & Runtime Decisions

| Concern | Choice | Rejected alternative |
|---|---|---|
| Language / framework | Go 1.21+, Gin | Spring Boot — thread-per-connection costs ~512 KB–1 MB per held SSE stream; 10k searchers is 5–10 GB of idle stacks vs ~50 MB of goroutines. Plus GC pauses of tens–hundreds of ms delay every pending match notification. |
| Redis client | `github.com/redis/go-redis/v9` | Hand-rolled RESP; `ClusterClient` also handles future sharding transparently |
| Spatial indexing | `github.com/uber/h3-go/v4` | S2 — H3's `gridDisk` is the primitive the whole k-ring design rests on |
| JWT | RS256 verification, public key only | HS256 shared secret — any holder could mint tokens |
| Config | Environment variables, parsed once at boot into a struct | Config files — env vars are what containers hand you |
| Logging | `log/slog` (stdlib, 1.21+), JSON handler, `request_id` on every line | Third-party loggers — no dependency needed since 1.21 |
| Metrics | Prometheus client, `/metrics` endpoint | Push-based — pull suits a horizontally scaled stateless service |
| Message broker | Kafka | RabbitMQ deletes on ack, so `session-created` could not serve as the durable record behind Pub/Sub, and the telemetry stream wants a replayable log |
| Database | **None.** Pooling holds no Postgres connection | Direct DB access — the zero-DB property is what makes the engine fast |

**Pooling and the engine are separate deployables** sharing Redis and nothing else. They scale independently: pooling on connection count, the engine on CPU.

**They live in one Go module with two binaries**, because they share Redis key formats, the queue payload struct, and the Lua scripts. In separate modules that coupling drifts silently — rename a JSON field in pooling and the engine still unmarshals the old name, gets a nil vector, and quietly treats every user as having no data for that category. Nothing crashes; match quality just degrades. In one module it does not compile until both are fixed.

```
matchmaking/                      ← one go.mod
├── cmd/
│   ├── pooling/main.go           → binary 1
│   └── engine/main.go            → binary 2
└── internal/
    ├── config/ models/ store/ spatial/ obs/ events/   ← shared
    ├── auth/ pool/ reaper/                            ← pooling only
    └── engine/ scoring/                               ← engine only
```

## 2.2 Graceful shutdown

Connection drop is the liveness signal (§4), which creates a hazard nothing else in this design has: **a rolling deploy would silently dequeue every user mid-search**, because every SSE stream on the terminating instance closes at once.

Two mechanisms close this:

**Drain on SIGTERM.** Fail the readiness probe immediately so the load balancer stops routing new joins, then hold existing streams open for `shutdown_drain_seconds` (default 60) before closing. Most searches complete within 90s, so the majority finish untouched.

**`/join` is idempotent, not an error.** If `SET searching:{user_id} 1 NX EX 900` fails, the user is already queued — a double tap *or* a reconnect. Neither is an error. Re-attach: subscribe to the notify channel, open the stream, return the **existing** `joined_at`, and do not `ZADD` again.

This preserves queue position across a reconnect, so the attempt ladder (§5.1) does not restart. It also means connection drop must **not** dequeue immediately — let `hb:{user_id}` lapse on its own 30s TTL, giving a reconnecting client a window to resume. The ghost reaper then handles anyone who genuinely left.

`409` is reserved for genuinely inconsistent state: the lock exists but no matching queue entry does.

---

# 3. Redis Key Design

| Key | Type | Created by | Expires | Purpose |
|---|---|---|---|---|
| `queue:h3:7:{hex}` | ZSET | pooling, on join | when last member removed (automatic) | The pool. Score = join time, member = `user_id` |
| `payload:{user_id}` | STRING | pooling, on join | `payload_ttl` (900s) | Queue payload JSON |
| `mm:work` | ZSET | pooling, on join (`ZADD NX`) | never (entries removed when hex empties) | Registry of hexes needing a pass. Score = next-due timestamp |
| `searching:{user_id}` | STRING | pooling, on join | `join_lock_ttl` (900s) | Join lock. `SET NX EX` |
| `hb:{user_id}` | STRING | pooling, on join + heartbeat | `heartbeat_ttl` (30s) | Liveness. Reaper evicts on expiry |
| `claim:{user_id}` | STRING | engine, on pairing | `claim_ttl` (10s) | Pair claim. `SET NX EX` |
| `prompted:{user_id}` | STRING | engine, on exhaustion | `prompted_ttl` (600s) | Idempotency guard for EXHAUSTED; also gates `/overnight` |
| `maxk_seen:{user_id}` | STRING | engine, at k=max | `maxk_seen_ttl` (900s) | Evidence the widest ring was actually searched |
| `notify:{user_id}` | Pub/Sub channel | engine publishes | n/a | Engine → pooling instance holding the stream |
| `session_expiry` | ZSET | chat service | never | Timer wheel. Score = due-at, member = session_id |
| `cooldown:{user_id}` | STRING | user service | `cooldown_hours` | Cached `cooldown_until`, write-through |
| `delivered:{session_id}` | STRING | pooling, on SSE write | `delivered_ttl` (300s) | Suppresses redundant push notification |
| `matched:{user_id}` | STRING | engine, at commit | `matched_ttl` (300s) | Session the user was paired into. Lets `/pool/status` answer "matched" after the queue entry is gone |

## 3.1 Exact formats and example values

```
queue:h3:7:871f0d48affffff
  → ZSET  { "3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071": 1735689600,
            "8a1c2d3e-4f50-6a7b-8c9d-0e1f2a3b4c5d": 1735689612 }

payload:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071
  → STRING  {"user_id":"3f2a1b4c-...","hex":"871f0d48affffff","joined_at":1735689600,...}

mm:work
  → ZSET  { "871f0d48affffff": 1735689615,
            "871f0d48bffffff": 1735689618 }

searching:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071   → "1"
hb:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071          → "1"
claim:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071       → "worker-7"
prompted:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071    → "1"
maxk_seen:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071   → "1"
delivered:9c8b7a6d-5e4f-3a2b-1c0d-9e8f7a6b5c4d   → "1"
cooldown:3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071    → "1735776000"

session_expiry
  → ZSET  { "9c8b7a6d-...": 1735862400 }
```

**No literal braces.** `{hex}` above is placeholder notation. In Redis Cluster `{...}` is hash-tag syntax and would change slot assignment. Cluster is deferred; when it arrives, add tags deliberately in `keys.go` and nowhere else.

**Score from Redis `TIME`, never the app clock.** Multiple pooling instances each have their own system clock and seconds of NTP drift is normal. Two things break otherwise, and neither produces an error:

1. **Ordering.** `ZRANGE 0 N` means "oldest first" — the fairness guarantee. A user on a fast instance gets a score in the future and sorts behind someone who joined later.
2. **The attempt ladder.** `attempt = floor((now − joined_at) / tick) + 1`. A `joined_at` 5s too high makes the user look newer, so they sit at a stricter floor longer than they have actually waited.

## 3.2 Durability: everything in Redis is reconstructible

**Redis runs without AOF.** Persistence is a server-wide setting and cannot be scoped to individual keys, so rather than pay AOF's write cost on heartbeats and claims that need none, nothing durable is kept in Redis at all.

| Key | If lost | Recovery |
|---|---|---|
| `queue:h3:7:{hex}` | searching users dropped | they are watching a spinner; they retry |
| `searching`, `hb`, `claim`, `prompted`, `maxk_seen` | short TTLs | self-healing |
| `cooldown:{user_id}` | cache miss | write-through; Postgres is the truth |
| `mm:work` | hexes unregistered | repopulated by the next join |
| `session_expiry` | **timers never fire** | **rebuild on boot** |

**The one exception.** `session_expiry` drives forced reveal at 48h and cleanup at 72h. Losing it silently strands sessions forever. On startup:

```sql
SELECT session_id, created_at FROM sessions WHERE status = 'ACTIVE';
```

then `ZADD session_expiry` at `created_at + forced_reveal_hours` and `+ session_cleanup_hours`. Idempotent — `ZADD` on an existing member overwrites the score, so running it on every boot is safe.

**The overnight queue is not in Redis.** It is a Postgres table; see §14.

## 3.3 Queue payload

```json
{
  "user_id": "3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071",
  "request_id": "a1b2c3d4-e5f6-7890-abcd-ef1234567890",
  "gender": "M",
  "target": "F",
  "age": 24,
  "age_min": 21,
  "age_max": 30,
  "hex": "871f0d48affffff",
  "joined_at": 1735689600,
  "seen": ["uuid", "uuid"],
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

**Subjective prompt categories.** `date_idea` ("your perfect date idea") and `affection` ("your way
of showing love") are free-text prompts embedded upstream, not structured traits. They are ordinary
categories as far as this subsystem is concerned — the open map means adding them required no change
to pooling and no change to the engine, only a weights entry (§11.2). They are subject to the same
64–128 dimension constraint as everything else (§3.5); the raw embedding stays in `pgvector`.

- **`hex`** — the user's home cell, needed for the centre-hex-owns-the-claim rule (§5).
- **`joined_at`** — duplicates the ZSET score deliberately. The engine reads payloads by `MGET` and would otherwise need a `ZSCORE` per user to derive the attempt number.
- **`seen`** — last 50 partners within 90 days. Checked in memory during matrix construction, so it costs nothing extra.
- **`vectors`** — open map. A `null` or absent entry means no data for that category, driving §6.2.
- **Lat/lng absent.** They existed only to derive `hex`.

**`vectors` is an open map, not fixed fields.** Categories will grow. Typing this as `map[string][]float64` means adding one requires **no change to pooling and no change to the engine**: the gateway starts sending it, config gains a weight, and §6.2 picks it up automatically.

```go
type Vectors map[string][]float64

// Has reports whether the user has usable data for a category — the I_k test of §6.2.
func (v Vectors) Has(category string) bool {
	vec, ok := v[category]
	return ok && len(vec) > 0
}
```

The authority on which categories count is the **weights config**, not the payload. A category in the payload but not the weights map is ignored. A category in the weights map but not a user's payload is treated as missing data — exactly `I_k = 0`.

**The performance objection and its answer.** A fixed struct resolves a field to a compile-time offset; a map hashes a string. At 500×500 pairs × 8 categories that is ~2M lookups, roughly 40 ms of hashing — not free against a tick whose scoring step is ~25 ms. The fix belongs in the engine, not in the type: **resolve each candidate's map into a fixed-order slice once at gather time**, ordered by the weights config, and the inner loop becomes slice indexing at struct-field cost. ~500 lookups instead of 2M. Parse once, index many.

**The type-safety objection and its answer.** A mistyped map key fails silently in general, but no Go code in this subsystem ever types a category name. Pooling unmarshals whatever arrives and never inspects it (invariant 15); the engine reads names from `CATEGORY_WEIGHTS`. The only entry point for a typo is that config string, which `ParseWeights` validates at boot (§11.4). The struct moves the failure to compile time, the map moves it to boot time — both land before any user is affected.

**`seen`: last 50 within 90 days, not a bloom filter.** At n=50 a bloom filter saves a few hundred bytes and costs exactness, deletability, and readability. Bloom filters win at 100,000+ entries.

**Hard rejections are separate and permanent.** If A explicitly rejected B post-reveal, that pair never re-forms. Small list, cheap to keep forever. The rolling window covers only soft outcomes — expired, ghosted, never revealed.

## 3.4 Why the payload is not the ZSET member

| Operation | Payload-as-member | Split |
|---|---|---|
| Enqueue | `ZADD` json | `SET payload:{id}` + `ZADD` id |
| Leave | reproduce exact bytes | `ZREM key user_id` |
| Re-attach | O(n) scan | `ZSCORE` + `GET` |
| Engine gather | `ZRANGE` | `ZRANGE` then pipelined `MGET` |

Cost: one extra round trip per hex for the engine, negligible against a 15s tick. Gains: trivial removal, O(1) re-attach, a much smaller ZSET, and a payload that can be updated without `ZREM`+`ZADD` resetting the score and therefore the attempt ladder.

## 3.5 Vector dimensionality is a hard constraint on profile creation

Subjective prompts are embedded by an LLM, typically 1536-dimensional. **Raw embeddings must never enter the queue payload.** As JSON floats, one such category costs roughly 20 KB per user; at `batch_cap_per_side = 500` a single hex's `MGET` would pull 10 MB every 15 seconds. That destroys the zero-DB property the payload exists to provide.

**Rule: the payload carries reduced *match vectors*, not raw embeddings.** The User & Profile service keeps the full embedding in `pgvector` and derives a compact vector — target 64–128 dimensions — for matching. PCA fitted on the corpus, a trained projection, or int8 quantization all work; the choice belongs to profile creation.

Budget at 128 dims: ~1.7 KB per category; eight categories plus `seen` and scalars lands near 15 KB per user, so a 500-user `MGET` moves ~7 MB.

## 3.6 On Redis Cluster (deferred)

A single node handles 100k+ ops/sec; build for that. If sharding ever happens, cross-slot multi-key ops fail — but §5's claim protocol needs no multi-key atomicity, so this stays a non-issue. **The one exception** is the empty-queue-delete Lua script (§4), which needs `queue:h3:7:{hex}` and `mm:work` in the same slot. Hash-tag the hex when that day comes.

---

# 4. Pooling Service Behaviour

## 4.1 HTTP surface

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/v1/pool/join` | Enqueue **and** open the SSE stream, in one request |
| POST | `/api/v1/pool/heartbeat` | Refresh `hb:{user_id}` |
| POST | `/api/v1/pool/overnight` | Enroll in the overnight batch, close the stream |
| DELETE | `/api/v1/pool/leave` | Exit — identical before or after the prompt |
| GET | `/api/v1/pool/status` | Polling fallback when SSE is unavailable |
| GET | `/healthz` | Liveness probe |
| GET | `/readyz` | Readiness probe — fails first on SIGTERM |
| GET | `/metrics` | Prometheus scrape |

**Join enqueues and streams in one request.** Splitting into POST-then-GET leaves a window where the user is queued but nothing is subscribed to `notify:{user_id}`; a match landing in that gap publishes to zero subscribers and is lost, degrading to polling. One request closes the window and makes connection lifetime exactly equal queue lifetime — which is what makes disconnect a trustworthy liveness signal.

Cost: browser `EventSource` only issues GET, so a future web client needs `fetch` with a `ReadableStream` reader. Irrelevant for a native mobile client.

**There is no `/decision` endpoint.** "Exit" from the prompt is behaviourally identical to leaving — dequeue, `DEL searching`, close stream — so it reuses `/leave`. The only genuinely new action is overnight enrollment.

**`/overnight` is guarded.** Only valid after the prompt has fired; otherwise a user could call it at t=5s and skip the live search entirely. Require `prompted:{user_id}` to exist, else `409`. That key already exists as the §5.1 idempotency guard — one key, two purposes, no new state.

## 4.2 Authentication

Pooling verifies the JWT itself. It does not trust the gateway for identity.

**`user_id` comes from the token's `sub` claim, never from the request body.** Reading it from the body would let any authenticated user enqueue as anyone by editing one field, making verification theatre. The body carries no `user_id`.

The gateway remains trusted for the *vectors* — it read them from Postgres under its own authority — but not for identity.

**RS256, not HS256.** A shared HMAC secret means every service that can verify a token can also mint one, so a leak anywhere is a full compromise. With RS256 the auth service signs with the private key and pooling holds only the public key.

Middleware order: signature valid → `exp` not passed → `sub` present → stash `sub` in the Gin context.

**Implementation note — Gin's `required` and zero values.** `binding:"required"` means *"not the zero value"*, not *"field was present"*. For `Age int`, zero **is** the zero value, so `"age": 0` is rejected as missing. Harmless here, but a trap for any future field where zero is legitimate. For such a field use a pointer (`*int`): `nil` means absent, `0` means zero. Same for `bool`, where `false` is indistinguishable from unset.

## 4.3 Join request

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
  "vectors": { "music": [0.1, 0.4], "books": null, "...": [] }
}
```

## 4.4 Join logic, step by step

1. **Gateway has already verified** cooldown, no active session, and attached vectors. Pooling re-verifies the JWT for identity.
2. **`SET searching:{user_id} 1 NX EX 900`.** If it fails, this is a **re-attach**, not an error — skip to step 7 and stream against the existing entry, reading `joined_at` with `ZSCORE`.
3. **Validate coordinates.** Latitude ±90, longitude ±180, reject NaN/Inf. Out of range → `422`.
4. **`lat,lng → h3.LatLngToCell(res 7)`** → hex string.
5. **Enqueue, pipelined:**
   - `SET payload:{user_id} <json> EX payload_ttl`
   - `ZADD queue:h3:7:{hex} <redis TIME> <user_id>`
6. **`ZADD mm:work NX <now> <hex>`** — register the hex as needing a pass. `NX` is load-bearing: a hex already registered has a due time the engine set, and a fresh join must not reset it. Without `NX`, a busy hex has its poll time pushed back by every new joiner and might never be processed — popular areas would be the ones that never get matched.
7. **`SET hb:{user_id} 1 EX heartbeat_ttl`**
8. **Register with the Notifier** (adds `notify:{user_id}` to the shared PubSub) and **open the SSE stream.** Hold both for the duration of the search.
9. **Emit `queued` event** immediately so the client knows it is in.

## 4.5 Status codes

| Code | Meaning |
|---|---|
| `200` + `text/event-stream` | Queued, stream open |
| `400` | Malformed JSON or missing required field |
| `401` | Missing, expired, or invalid token |
| `409` | Lock held but no matching queue entry — inconsistent state |
| `422` | Latitude outside ±90 or longitude outside ±180 |
| `503` | Redis unreachable |

`422` is deliberately distinct from `400`: a malformed body is a client bug, out-of-range coordinates are a data bug, and the logs should tell them apart.

## 4.6 The held connection: SSE

The client holds a **Server-Sent Events** stream open for the duration of the search. `text/event-stream` over plain HTTP, served via Gin's `c.Stream()`.

**Why SSE over WebSocket.** The traffic is genuinely one-directional — the server pushes `match` and `exhausted`; the client's replies (choose overnight, exit, heartbeat) are ordinary POSTs. SSE is plain HTTP, so it traverses proxies without upgrade negotiation, needs no third-party library, and reconnects automatically in browsers. WebSocket would add `gorilla/websocket` and a bidirectional frame loop to carry traffic that only flows one way.

**What SSE costs.** No protocol-level ping/pong, so liveness rides on an explicit `POST /pool/heartbeat` refreshing `hb:{user_id}`, plus TCP disconnect detection via the request context. Also: SSE over HTTP/1.1 counts against the browser's ~6-connections-per-origin cap. Irrelevant for a native mobile client, worth knowing if a web client is ever built.

**Events:**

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

`ping` every `sse_ping` seconds (default 20) stops proxies reaping an idle connection.

## 4.7 Why a held connection and not a webhook

A webhook is server→server. The client is a mobile app behind carrier NAT — you cannot originate a connection to it. The held connection solves three problems at once: it delivers the prompt, it delivers the match result instantly, and **disconnect is the liveness signal**, so it doubles as the heartbeat.

Fallback for clients that cannot hold one: `GET /pool/status` polling at 2s plus an explicit heartbeat ping.

## 4.8 Heartbeat mechanism

| Aspect | Value |
|---|---|
| Endpoint | `POST /api/v1/pool/heartbeat` |
| Client interval | 10s |
| Key TTL | 30s (`heartbeat_ttl`) |
| Tolerance | 2 missed beats before eviction |

`heartbeat_ttl` **must** be shorter than `join_lock_ttl` — otherwise a user could have live liveness with no lock, and `/join` would enqueue them a second time. Enforced in config validation.

## 4.9 Leave logic

`DELETE /api/v1/pool/leave` →

1. `ZREM queue:h3:7:{hex} <user_id>`
2. `DEL payload:{user_id}`, `DEL searching:{user_id}`, `DEL hb:{user_id}`
3. Unregister from the Notifier, close the SSE stream

Idempotent. Also used for the "exit" option on the EXHAUSTED prompt.

**A dropped connection is not a leave.** Closing the stream does not dequeue — `hb:{user_id}` is left to expire on its own 30s TTL so a reconnecting client can resume its queue position (§2.2). The ghost reaper collects anyone who does not come back.

## 4.10 Ghost reaping

A background goroutine sweeps for queue members whose `hb:{user_id}` has expired and removes them. With async chat this is a quality issue rather than a correctness one — a matched-but-absent user now just leaves a message in an inbox — but it still wastes a match slot, so keep it.

## 4.11 Empty-queue race

When a worker finds a hex empty and `ZREM`s it from `mm:work`, a concurrent join could land between the check and the removal, orphaning that user forever — no worker will ever look at their queue again.

**The emptiness check and the `ZREM` must be one Lua script.** See §5.

---

# 5. Matching Engine Loop

Per tick, per worker:

## Step 1 — Lease work

```lua
-- KEYS[1] = mm:work
-- ARGV[1] = now (unix seconds)
-- ARGV[2] = now + lease_ttl
-- returns: hex string, or false if nothing is due
local due = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, 1)
if #due == 0 then
    return false
end
redis.call('ZADD', KEYS[1], 'XX', ARGV[2], due[1])
return due[1]
```

Single key, atomic, cluster-safe.

**Why atomic:** between "find a due hex" and "push its next-due forward", a second worker could find the same hex and both would process it. The gap is milliseconds, but with many workers polling on a tick it is hit routinely.

A dead worker's lease simply expires and another picks the hex up — this is what makes workers interchangeable and **rules out region pinning**, which would create hot spots (one worker owns Mumbai, another a village) and a manual rebalancing problem on every deploy.

**`now` comes from Redis `TIME`, not the worker's clock** — same reasoning as the ZSET score (§3).

**Argument formatting trap.** Lua receives every `ARGV` entry as a string. Format int64 values explicitly with `strconv.FormatInt` rather than letting the Redis client format them: a client may emit scientific notation (`1.7e9`), which compares wrongly against a ZSET score and **fails silently** — the `ZRANGEBYSCORE` matches nothing, and hexes stay permanently un-leased with no error anywhere.

## Step 2 — Gather

Read the centre hex plus its k-ring, where each user's permitted `k` is a function of their own wait time (§7). Reads are non-atomic and may be slightly stale — staleness costs a wasted comparison, not correctness.

```
ZRANGE queue:h3:7:{hex} 0 499     → user IDs, oldest first
MGET payload:{id1} payload:{id2} ...  → payloads, one round trip
```

**Ring membership must survive gathering.** §6.3's distance penalty is indexed by ring, so each candidate carries the `k` it was found at. Do not flatten the rings into one list.

**`gridDisk` returns a filled disk, not a ring** — 1, 7, 19 cells at k=0,1,2. Difference successive disks to get exact rings: 1, 6, 12.

## Step 3 — Cap

Take the **oldest N per side** via `ZRANGE 0 N`. Default N = 500 (`batch_cap_per_side`). The timestamp score gives fairness for free; anyone deferred is by definition newer than everyone processed.

## Step 4 — Filter

Drop pairs failing:
- gender/target compatibility
- mutual age range (`A.age` within `B.age_min..B.age_max` **and** vice versa)
- `seen` list (either direction)
- permanent hard-reject list
- claim state

## Step 5 — Score

Build the matrix (§6). 500×500 ≈ 250k comparisons ≈ 25 ms in Go — comfortable inside a 15s budget with room for many hexes per worker.

## Step 6 — Solve

Greedy descending (§6.4).

## Step 7 — Claim

```
SET claim:{A} <worker_id> NX EX 10
  → if OK:  SET claim:{B} <worker_id> NX EX 10
       → if OK:   commit
       → if fail: DEL claim:{A}, skip this pair
```

**Centre-hex-owns-the-claim.** When processing centre hex X, a worker may only *claim* users whose home hex is X. Ring users are candidates but never claimants. Without this, pair (A,B) gets evaluated from both A's and B's centre — duplicate CPU and unnecessary claim contention. With it, every user is owned by exactly one centre.

**Why claim-based instead of atomic reads.** Making the *read* atomic across hexes is impossible under Redis Cluster (cross-slot) and unnecessary. Making the *claim* atomic is trivial (single key) and sufficient. **This is the decision that dissolves the entire geographic-vs-hash-partitioning tension** — geographic adjacency and hash distribution are in direct opposition, and no key scheme can preserve both.

## Step 8 — Commit

1. `SET matched:{A} <session_id> EX matched_ttl`, same for B — **before** step 2
2. `ZREM` both from their live queues
3. `DEL searching:{...}`, `DEL prompted:{...}`, `DEL maxk_seen:{...}`, `DEL payload:{...}`
4. Emit `session-created` to Kafka
5. `PUBLISH notify:{user_id}` for both

**`matched:` is written first, and is not cleared by step 3.** It is the only thing that survives the commit, and it exists so `GET /pool/status` can answer "matched" with a session id after the queue entry is gone. Writing it after the clear would leave a window where a polling client sees `not_found` for a match that already formed — which is precisely the case §5.1 promises is recoverable.

Overnight-queue eviction is handled downstream by Spring Boot's `session-created` consumer (§14) — the engine holds no Postgres connection.

**Kafka `session-created` payload:**

```json
{
  "session_id": "uuid",
  "user_a": "uuid",
  "user_b": "uuid",
  "hex_a": "871f0d48affffff",
  "hex_b": "871f0d48bffffff",
  "ring": 1,
  "raw_score": 0.70,
  "effective_score": 0.65,
  "attempt": 3,
  "created_at": 1735689645,
  "request_id_a": "uuid",
  "request_id_b": "uuid"
}
```

**Store the raw score alongside the effective one.** Tuning the distance penalty later requires knowing what the unpenalized score was.

## Step 9 — Reschedule

```lua
-- KEYS[1] = queue:h3:{res}:{hex}
-- KEYS[2] = mm:work
-- ARGV[1] = hex
-- ARGV[2] = next due (unix seconds)
-- returns: 0 if deregistered, 1 if rescheduled
if redis.call('ZCARD', KEYS[1]) == 0 then
    redis.call('ZREM', KEYS[2], ARGV[1])
    return 0
end
redis.call('ZADD', KEYS[2], 'XX', ARGV[2], ARGV[1])
return 1
```

**Why atomic:** this is the empty-queue race. A worker reads `ZCARD == 0` and decides to `ZREM` the hex. Between those two commands a new user joins. The `ZREM` lands, the hex vanishes from the registry, and that user waits forever. Inside one script there is no between.

---

# 5.1 Notification Path

**The problem.** The engine is a separate process on a separate machine. The client's held connection lives on whichever *pooling* instance the load balancer happened to pick. The engine cannot write to it directly.

```
Pooling, on join:
    ps.Subscribe(notify:{user_id})        ← shared PubSub, see below

Engine, on commit:
    PUBLISH  notify:{user_id}  {"type":"MATCH","session_id":"..."}

Engine, on attempt 6 exhausted with no match:
    SET prompted:{user_id} 1 NX EX 600     ← idempotency guard
    if NX succeeded AND maxk_seen:{user_id} exists:
        PUBLISH notify:{user_id}  {"type":"EXHAUSTED"}

Pooling, on message:
    route by user_id → that user's SSE stream
    MATCH:      write event, SET delivered:{session_id}, close, DEL searching
    EXHAUSTED:  write event, keep connection open, await the user's choice
```

## One PubSub connection per instance, not per user

A Redis connection in subscribe mode cannot serve normal commands, so every `Subscribe()` call allocates a dedicated TCP connection. Subscribing per searching user would mean 10,000 connections at 10,000 concurrent searchers — and `maxclients` defaults to 10,000. The service would fail precisely when it started succeeding.

Instead each pooling instance opens **one** `PubSub` at startup and adds or removes channels on it as users join and leave. Messages arrive on one Go channel and an in-process registry (`map[userID]chan`) routes each to the right SSE stream.

Per-user channels are kept rather than one broadcast channel so **Redis does the filtering** — an instance is never woken for a user it does not hold.

## Why Pub/Sub is acceptable despite being fire-and-forget

Kafka `session-created` is the durable record. Pub/Sub is only the low-latency nudge. A dropped message means the client falls back to `GET /pool/status` polling and still finds its session — degraded latency, not lost data.

**Why Kafka does not replace Pub/Sub for the SSE nudge.** The engine cannot know which pooling instance holds a given stream, and needs to reach that specific process in well under a second. Kafka would require every ephemeral pooling instance to run its own consumer group — churning group membership on every autoscale, and committing offsets for a subscription meaningless after restart — to carry a message whose value expires in 200 ms.

## Attempt number is derived, not stored

`attempt = floor((now − joined_at) / tick) + 1`, computed from the ZSET score. No counter is kept anywhere.

**Why not a stored `INCR attempt:{user_id}` counter:**

| Situation | Derived | Stored counter |
|---|---|---|
| Engine keeping up | identical | identical |
| Hex unprocessed for 45s | jumps to attempt 4, skips two floors | attempt 2, floors preserved |
| Lease expires, hex re-picked up | no effect | **double increment**, floor skipped |
| Worker retry | no effect | **double increment** |

Lease expiry and re-pickup are *normal* events in this design, not exceptional ones. A stored counter makes the engine non-idempotent against its own ordinary failure mode.

**The semantic argument.** The floor encodes the *user's* patience — "you have been waiting 45 seconds, so a weaker match is now acceptable." From the user's side 45 seconds is 45 seconds regardless of how many times the engine happened to look at them. If workers are overloaded, users are waiting longer in real time, and loosening faster is the correct degradation. A stored counter would hold them at a strict floor precisely when their wait is worst.

**Where derivation lies, and the fix.** Under heavy load a user can cross `attempt > max_attempts` in wall-clock terms without ever having been evaluated at k=2 — and would then be told "we searched everywhere" when only one ring was tried.

```
Engine, when a user is evaluated at k = max_k:
    SET maxk_seen:{user_id} 1 EX 900

Before publishing EXHAUSTED, require BOTH:
    attempt > max_attempts
    maxk_seen:{user_id} exists
```

This is the only piece of per-attempt state in the system, and it is set once rather than incremented.

## Non-response to the prompt

If the user does not answer, the default is **exit**. The connection drops, `searching:{user_id}` and `prompted:{user_id}` expire, and the user is removed from the queue. Never enrol someone in the overnight batch they did not choose.

## 5.2 Two delivery paths: SSE for the present user, push for the absent one

| Trigger | Recipient state | Channel |
|---|---|---|
| Live match formed | watching a spinner | SSE |
| Search exhausted | watching a spinner | SSE |
| Overnight match at 4 AM | asleep, no connection | push |
| New message in an async session | not in the app | push |
| Reveal became available | may be anywhere | push |
| "Profile reveals in 4 hours" (t+44h) | may be anywhere | push |
| Session expiring / ghost threshold crossed | not in the app | push |

A **Notification Service** owns the push path: a separate deployable consuming Kafka and talking to FCM/APNs. Not a change to the engine — it already emits `session-created`, and this is simply another consumer.

**One topic, multiple consumer groups.** Chat Service and Notification Service both subscribe to `session-created` with different `group.id` values. The engine must not know who its consumers are.

## 5.3 Suppressing the double notification

A user in the app receives the match over SSE and would then receive a push for the same event — which reads as a bug.

**Marker:** after a successful SSE write, pooling sets `delivered:{session_id}` with a short TTL. The Notification Service consumes `session-created` after a small delay (a few seconds) and skips any session already marked delivered.

Relying on the mobile OS to suppress foreground notifications is not portable across Android and iOS, so suppression is server-side. The marker is best-effort: if lost, the user sees a redundant notification — cosmetic, not incorrect.

---

# 6. Scoring

## 6.1 Hard filters

Gender/target compatibility · mutual age range · `seen` (90d / 50) · permanent hard-reject list · claim state.

## 6.2 Dynamic weight normalization

Let `K` = the set of vector categories, each with base weight `w_k` summing to 1.0. Let `I_k = 1` iff **both** users have data for category k.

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

**Edge case:** if `Σ I_k · w_k = 0` (no shared categories at all), the score is undefined. **Treat as ineligible rather than dividing by zero.**

**Orthogonal is not the same as missing.** If both users have data for category k (`I_k = 1`) but the vectors are orthogonal (cosine = 0.0), that category **still counts in the denominator**. It contributes 0 to the numerator while its weight `w_k` remains in the divisor, so "shared but incompatible" scores strictly worse than "never shared" — which is correct, and follows directly from the formula. Stated explicitly because it is easy to implement as a drop-out by accident, and the two cases must stay distinguishable.

## 6.3 Distance penalty

Distance is a real cost to the user, so a distant candidate must be *better* to be worth taking. Applied per candidate, based on which ring it was found in relative to the centre hex:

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

Greedy takes X — better even after paying the distance cost. Z looked acceptable on raw score but is not worth 3 km.

**Why a penalty rather than a floor that rises when the ring widens.** An oscillating floor can only cut the bottom off a list greedy has already sorted; it cannot change the ordering, so it never actually prefers a near match over a far one. It also judges the whole batch by a single number, so a good nearby candidate gets rejected simply because a strict pass happened to be scheduled — and forms anyway 15 seconds later. The penalty is per-candidate, changes the sort order, and never delays a match that already qualified.

## 6.4 Greedy descending

Sort all surviving pairs by **effective** score descending; walk the list; take any pair where both users are still unclaimed.

O(N² log N), typically within 5–10% of optimal. True Hungarian is O(N³) — at N=1000 that is ~10⁹ ops, which does not fit a 15s tick across many hexes. Revisit only if measurement shows a real quality gap.

---

# 7. Timing & Thresholds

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

The prompt offers two options: **join the overnight queue**, or **exit**. There is no third "search wider" option, because by this point there is nothing wider left to try at this resolution.

This is a simplification of the original three-option design. The old ladder needed a prompt mid-way because widening meant physically moving the user between resolution queues, which was a decision with a cost. Under k-ring expansion, widening is free and invisible, so the only real decision left is the one the user actually has to make: wait until morning, or give up.

**While the user decides, they stay in the queue** and the engine keeps evaluating them at k=2 / floor 0.35. It costs nothing, and a match arriving mid-dialog is free upside. The prompt must therefore be idempotent.

## Symmetry rule

A pair may only form if **both** users' current k covers the grid distance between them. Otherwise an impatient user at k=2 gets matched to someone 6 km away who has waited 10 seconds and has not agreed to that reach.

Note this is independent of the distance penalty: one gates **eligibility**, the other **prices** it.

## Why a decaying floor rather than no floor

One-session-at-a-time makes every match expensive — a bad pairing locks both users out for up to 72 hours. A user who waits for the overnight batch (city-wide, much deeper pool) is better served than one paired at 0.15 who burns two days on it. Below the k=2 floor, users go to overnight rather than being force-paired.

## Pentagons

12 cells per resolution are pentagons where `gridDisk` returns fewer neighbours, and some builds pad with zero values. Almost all sit in ocean by design. Handle the shorter return gracefully; do not crash.

---

# 8. Session Lifecycle

One **blind** session at a time. Pooling rejects any join request from a user with an open session.

```
CREATED
   │
   ├── 25 messages ──────────────► REVEAL_AVAILABLE (either may propose;
   │                                                  mutual consent unlocks)
   │
   ├── mutual consent (any time) ─► REVEALED
   │
   ├── t+44h ────────────────────► push: "your profile reveals in 4 hours"
   ├── t+48h ────────────────────► REVEAL_FORCED (unconditional)
   │
   ├── t+72h ────────────────────► AUTO_EXPIRED
   │
   ├── reject ───────────────────► CLOSED (see §9)
   └── ghost-exit ───────────────► CLOSED (see §9)
```

| Timestamp | Event |
|---|---|
| 25 messages | Reveal becomes available |
| any time, mutual consent | Reveal |
| t + 24h | Free exit window opens (§9) |
| t + 44h | Push warning |
| t + 48h | Forced reveal, unconditional |
| t + 72h | Auto-expiry and cleanup |

Forced reveal at 48h is a backstop, not the main path — the 24h free exit means anyone unenthusiastic leaves well before it fires. It only ever triggers on sessions where both parties are still engaged, or where someone has been inattentive for two full days.

The 24-hour gap between forced reveal (48h) and cleanup (72h) is the decision window after reveal.

## 8.1 Ghost exit (instant)

Silence threshold, scaled by engagement:

| Messages exchanged | Partner must be silent for |
|---|---|
| < 10 | 30 minutes |
| ≥ 10 | 6 hours |

**Anchor.** The threshold is measured from the *partner's* last message. If the partner has never sent one, it is measured from **session creation** — otherwise a session where nobody has spoken has no anchor at all and the rule is undefined. This case is common for overnight matches, created while both users are asleep (§14).

Once crossed, the waiting user gets a **leave now** button. Tapping it ends the session **immediately** — no additional waiting period. The silent party takes the ghost penalty; the leaver takes none and may requeue instantly.

**Tie-break:** the deletion request is only permitted if the requester's own last message is **more recent** than the other party's. Without this, whoever opens the app first after mutual silence gets to declare the other the ghost — and filing first becomes a strategy.

**Zero-message exception.** If neither party has ever sent a message, the tie-break has nothing to compare and the rule is undefined. In that case either user may end the session once the threshold has passed, and **neither is penalized** — silence by both parties from the outset is a mutual non-start, not a ghosting. It increments `ghost_count` for neither.

---

# 9. Penalty Table

**Cooldowns apply only to the party who caused the exit.** A user who is rejected, or who is left by a ghost, pays nothing and may requeue immediately.

| Event | Who pays | Cooldown | Notes |
|---|---|---|---|
| Explicit reject, early | rejecter only | 24h | Default |
| Explicit reject, ≥25 messages **AND** ≥2h elapsed | nobody | none | Both conditions required |
| Explicit reject, ≥24h elapsed | nobody | none | Time alone is sufficient here |
| Leave without rejecting | ghost only | ghost path | Governed by §8.1 thresholds |
| Ghost — 1st in 30d | ghost only | 24h | Same as rejecting: no advantage to silence |
| Ghost — 2nd in 30d | ghost only | 48h | |
| Ghost — 3rd+ in 30d | ghost only | 72h | Capped |
| Mutual 72h auto-expiry, both silent | nobody | none | Increments `ghost_count` for both |

**Why 25 messages needs the 2h floor.** Without it, the optimal strategy is match → fire 13 junk messages → reject free → requeue. That makes rapid churn cheaper than honest early rejection, inverting the mechanic the cooldown exists to enforce. The time floor is unfakeable without actually waiting.

**Why ghosting must cost at least as much as rejecting.** Async chat makes silent abandonment strictly easier than an explicit reject. If ghosting were cheaper, everyone would ghost, and the honest option would be selected against.

**The 24h free exit is unconditional.** It applies **regardless of the other person's engagement**. A user 40 messages deep with an actively replying partner may still reject and walk at 24h with no cooldown, leaving that partner with no reveal and no recourse.

This is deliberate, not an oversight. One-session-at-a-time makes the session a lockout, and the free exit is the pressure valve that stops it becoming a trap. Making the exit conditional on the partner having disengaged would mean the most engaged conversations are the hardest to leave — precisely backwards.

**The two exit paths are not symmetric.** Rejecting after 24h is free. *Leaving without rejecting* is not a separate free path — it is the ghost path, and §8.1's silence thresholds decide who pays. A user who wants out cleanly must say so.

**Schema additions:** `ghost_count INT`, `ghost_window_start TIMESTAMPTZ` on `users`.

**Implementation note:** the Kafka `match-rejected` consumer must carry the identity of the *rejecter*, not just the pair, or Spring Boot cannot apply the "causer only" rule.

---

# 10. Cache Coherency

`cooldown:{user_id}` must be **write-through**, not TTL-only. The cooldown is written by the Kafka rejection consumer; if the cache only expires lazily, a user who just rejected someone can requeue until the TTL lapses. The rejection handler writes Postgres *and* the cache in the same unit of work.

---

# 11. Configuration

Nothing numeric is a constant. Every value below is an environment variable, parsed once at boot into a typed struct, with fail-fast validation.

## 11.1 Pooling service

```bash
PORT=8080
SHUTDOWN_DRAIN=60s
LOG_LEVEL=info

REDIS_ADDR=localhost:6379
REDIS_PASSWORD=
REDIS_DB=0

JWT_PUBLIC_KEY_PATH=./keys/jwt_public.pem

H3_RESOLUTION=7
MAX_K=2

JOIN_LOCK_TTL=900s
PAYLOAD_TTL=900s
HEARTBEAT_TTL=30s
PROMPTED_TTL=600s
MAXK_SEEN_TTL=900s
DELIVERED_TTL=300s
MATCHED_TTL=300s
REAPER_INTERVAL=30s
SSE_PING=20s
```

## 11.2 Matching engine

```bash
BATCH_TICK=15s
ATTEMPTS_PER_K=2
SCORE_FLOORS=0.75,0.65,0.60,0.50,0.45,0.35
DISTANCE_PENALTY=0.00,0.05,0.10
BATCH_CAP_PER_SIDE=500
CLAIM_TTL=10s
WORK_LEASE_TTL=30s
CATEGORY_WEIGHTS=music:0.15,books:0.10,cinema:0.10,travel:0.10,date_idea:0.15,affection:0.15,chat_style:0.25
```

**Seven categories.** `date_idea` and `affection` are the subjective free-text prompts (§3.3). The
split puts 0.55 on the conversational and subjective signals (`date_idea` + `affection` +
`chat_style`) and 0.45 on structured taste (`music`, `books`, `cinema`, `travel`) — defensible for
an app where conversation is the only pre-reveal signal, but **a guess like every other number here**
(§15.3). It is config precisely so it can move once §12's metrics exist.

Note `chat_style` is the weight key, but the payload carries `chat_own` and `chat_pref` — the
dual-sided formula in §6.2 reads both under that one weight. Neither `chat_own` nor `chat_pref`
appears in `CATEGORY_WEIGHTS`.

## 11.3 Owned by other services

`seen_window_days` · `seen_max_entries` · `silence_threshold_low` / `_high` · `engagement_message_threshold` · `reveal_message_threshold` · `forced_reveal_hours` · `session_cleanup_hours` · `free_exit_hours` · `free_reject_min_messages` / `_min_hours` · `cooldown_hours` · `ghost_escalation[]` · `overnight_batch_hour` · `overnight_resolution` · `overnight_grace_hours`

## 11.4 Validation enforced at boot

| Rule | Why |
|---|---|
| `H3_RESOLUTION` in 0–15 | Library constraint |
| `len(SCORE_FLOORS) == (MAX_K+1) * ATTEMPTS_PER_K` | Otherwise the engine indexes out of bounds in its hot loop |
| `SCORE_FLOORS` non-increasing | A rising floor silently breaks the "nothing that qualified at N is disqualified at N+1" guarantee |
| `len(DISTANCE_PENALTY) == MAX_K + 1` | One penalty per ring level |
| `HEARTBEAT_TTL < JOIN_LOCK_TTL` | Otherwise live liveness with no lock → `/join` enqueues twice |
| `PAYLOAD_TTL >= JOIN_LOCK_TTL` | A payload expiring before its queue entry strands the user |
| `CATEGORY_WEIGHTS` sums to 1.0 | §6.2 assumes it |
| `BATCH_TICK` > 0 | The attempt ladder divides by it; integer division by zero panics, and a panic in a request path kills the instance |
| `ATTEMPTS_PER_K` >= 1 | Same indexing assumption as the floor count |
| `REAPER_INTERVAL` > 0 | `time.NewTicker` panics on a non-positive duration, taking the reaper goroutine and the process with it |

Fail-fast matters: crashing at boot means the deploy fails visibly and the old version keeps serving. The alternative is a service that starts healthy, passes readiness, and 503s on every request.

---

# 12. Metrics

Build these on day one. You cannot tune the §7 table without them, and that table is the single biggest lever on user experience.

| Metric | Type | Drives |
|---|---|---|
| Queue depth per hex | histogram | Whether `batch_cap_per_side` is right |
| Wait-time-to-match | histogram | The k-ring timings |
| Match rate by k level | counter | Whether rings widen fast enough |
| Match rate by attempt number | counter | The floor values |
| Raw vs effective score distribution, split by ring | histogram | **The distance penalty.** If k=1 and k=2 matches almost never form, the penalty is too steep; if they form at the same rate as k=0, it is too shallow |
| Prompt reach rate (% reaching attempt 6) | gauge | Whether the ladder is long enough |
| Prompt option split (overnight vs exit) | counter | Whether overnight is worth its complexity |
| Overnight queue size | gauge | Batch sizing |
| Overnight next-morning match rate | gauge | Whether the batch works |
| Session outcome distribution (revealed / rejected / ghosted / expired) | counter | Product health |
| Ghost rate per user | histogram | **The tail matters more than the mean** |
| Claim contention rate | counter | Hexes too dense for the current cap |
| SSE connections held per instance | gauge | Autoscaling signal |
| Re-attach rate | counter | A spike means connection instability |
| Empty-queue deregistrations | counter | Churn in `mm:work` |
| Work lease expiries | counter | Workers dying or overloaded |

---

# 13. Deferred to v2

| Item | Why deferred |
|---|---|
| LLM profile builder (FastAPI) | v1 has manual profile creation; LLM onboarding is a premium feature |
| ML catfish verification | Stub returns `true` in v1; needs a trained model and a selfie pipeline |
| NLP moderation service | Needs Kafka telemetry flowing first; no data to tune against yet |
| Redis Cluster + hash tags | A single node does 100k+ ops/sec. Build for that |
| Hungarian solver | O(N³) does not fit the tick. Revisit only if metrics show a real quality gap vs greedy |
| Bloom filters for `seen` | At n=50 they cost exactness and deletability to save a few hundred bytes |
| Demographic bucketing in the queue key | Fragments sparse hexes; awkward beyond binary orientation models. **Noted explicitly because key formats are painful to migrate** |
| Chronic-ghost throttling beyond the escalation ladder | Needs ghost-rate data first |
| Binary payload encoding | Only if JSON size shows up in metrics |
| Overnight batch internals | Interface is decided and binding (§14); the algorithm is out of scope |

---

# 14. Overnight Batch Interface

The batch's *own* algorithm is out of scope. Its interface with the live matchmaking path is decided below and is **binding**.

- Stored in **Postgres**, not Redis (§3.2). Durability is required — the enrollment survives 8 hours and at least one deploy.
- Runs at ~4 AM, city-wide pool, coarse resolution (res 5).
- Wants a **different algorithm**: with the whole city in memory and no latency pressure, global max-weight matching is affordable and materially better than greedy.
- Location is up to 8 hours stale. **Decision: accept it, do not re-confirm.** Re-confirming would require waking the client at 4 AM, which defeats the purpose. At res 5 the cell is large enough that overnight drift is mostly absorbed, and dropping anyone with stale location would empty the batch entirely.
- Delivery is straightforward now that chat is async — create the session, fire a push notification.

## 14.1 Storage: a Postgres table, not a Redis queue

```sql
CREATE TABLE overnight_queue (
    user_id     UUID PRIMARY KEY REFERENCES users(user_id),
    h3_res7     VARCHAR(16) NOT NULL,
    enrolled_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX ON overnight_queue (h3_res7);
```

**Resolution 7, not 5 — amended 2026-09-22.** The original interface asked for a res-5 cell. Pooling cannot produce one: the queue payload strips lat/lng (§3.3), and res-7 → res-5 conversion is unreliable because H3 parents do not cleanly contain their children.

That is not merely an implementation inconvenience. It is the **same geometry that ruled out hierarchical roll-up** for the live path (decision 23), and partitioning the overnight pool by parent cell would reintroduce the failure it was rejected for: two users either side of a res-5 boundary would never be compared, in exactly the sparse conditions the overnight batch exists to serve.

**Consequence for the batch:** it groups by expanding k-rings from res 7 in memory — the same primitive the live engine already uses — rather than hard-partitioning by parent cell. With the whole city in memory and no latency pressure this is cheap, and it lets a distance penalty price separation continuously instead of a cell boundary cutting it off.

**No vectors in the row.** The live queue carries a self-contained payload because the engine runs every 15 seconds and cannot afford a database round trip. The overnight batch runs once a day and is *already* querying Postgres to re-validate eligibility — so it joins `user_vectors` for free. Three columns instead of a 4 KB blob per user.

**Enrollment path.** Pooling handles the prompt response but holds no Postgres connection. It emits a Kafka `overnight-enrolled` event; Spring Boot, which already owns Postgres, performs the insert. Enrollment is not latency-sensitive.

## 14.2 The session slot is consumed at creation

An overnight match occupies the user's single session slot the moment it is created at 4 AM, not when they first open it. Three consequences, all needing handling:

**1. The batch must re-validate eligibility at execution, not trust the queue entry.** A user who joined at 11 PM may, in the intervening five hours, have found a live match, rejected someone and acquired a cooldown, or updated their profile. The queue entry is stale by definition. Before pairing anyone, the batch re-checks: no active session, no active cooldown, still verified. Anyone failing is dropped.

**2. A live match removes the user from the overnight queue.** If someone opts into overnight at 11 PM, tries a live search at 1 AM, and matches — their overnight entry has to go. Otherwise the 4 AM batch either pairs them into a second session (violating one-at-a-time) or wastes a slot discovering they are ineligible.

**Rule:** the live engine cannot delete a Postgres row (it holds no DB connection). Eviction rides the existing `session-created` Kafka event: Spring Boot's consumer issues `DELETE FROM overnight_queue WHERE user_id IN (a, b)`. Unconditional — a no-op if they were never enrolled.

The 4 AM re-validation is the backstop. Even if the delete is late or lost, the batch re-checks for an active session and drops them anyway. **The delete is an optimization; the re-validation is the correctness guarantee.**

**3. Ghost penalties need a grace period.** Both users are asleep at 4 AM. Under the §8.1 anchor rule, the silence threshold runs from session creation, so by 8 AM a zero-message session is four hours past the 30-minute mark — either user could end it and, under the normal rule, the other would be penalized for not having opened the app at 4:30 AM. That is obviously wrong.

Overnight sessions therefore get a **grace window: creation + 6h.** No ghost penalty applies before it. Ending the session inside the window is a mutual non-start — no cooldown for either party, no `ghost_count` increment. After it, normal §8.1 rules apply.

Chosen over "10 AM local" because it needs no timezone handling. The batch would otherwise have to know each user's local offset, store it, and cope with a pair spanning two zones — for a boundary that is arbitrary either way. Creation + 6h is a single timestamp comparison and puts the window's end at 10 AM anyway for a 4 AM batch.

**Also note:** the 48h forced-reveal and 72h cleanup clocks both start at 4 AM, not at first open. A user who opens the session at 8 AM has already burned four hours of both. Acceptable, but the effective decision window is shorter than it looks for overnight matches.

---

# 15. Design Status

**Frozen.** Every decision blocking the Spatial Pooling Service and Matching Engine is made.

## 15.1 What is frozen

| Area | Decision |
|---|---|
| Storage | Redis, deterministic keys, services stateless |
| Durability | No AOF; everything reconstructible; `session_expiry` rebuilt on boot |
| Resolution | H3 res 7, k-ring expansion |
| Ladder | 6 attempts, 15s tick, 2 per ring, monotone floors 0.75→0.35 |
| Distance | Per-candidate penalty 0.00 / 0.05 / 0.10 by ring |
| Solver | Greedy descending, oldest 500 per side |
| Attempt | Derived from ZSET score; `maxk_seen` gates the prompt |
| Prompt | Engine-triggered after attempt 6, two options, exit on no response |
| Transport | SSE, heartbeat POST, one shared PubSub per instance |
| Atomicity | Single-key claims; Lua for leasing and the empty-queue race |
| Repeats | Last 50 within 90 days in payload; permanent list for hard rejects |
| Sessions | One at a time, blocking |
| Penalties | Causer only; ghost ladder 24/48/72h |
| Reveal | 25 messages, forced at 48h, cleanup at 72h |
| Overnight | Postgres table; slot consumed at creation; grace = creation + 6h |
| Auth | RS256 in-service; `user_id` from `sub` |
| Deploy | Drain on SIGTERM; idempotent re-attach |

## 15.2 Owned by other services

| Item | Owner |
|---|---|
| Base weights `w_k` per category | Profile creation + engine config |
| Vector dimensionality per category | Profile creation (constrained to 64–128 dims by §3.5) |
| Reduction method (PCA / projection / quantization) | Profile creation |
| Overnight batch algorithm | Overnight batch service |
| Session state machine implementation | Chat service |
| Cooldown write-through | User service |
| Push delivery | Notification service |

Pooling treats vectors as opaque — it unmarshals into `[]float64`, never inspects them, and re-marshals into Redis. Neither weights nor dimensionality blocks this service.

## 15.3 Honest caveats and risks

**Every number in §6.3 and §7 is a guess.** The ladder timings, the score floors, the distance penalties — none are grounded in data, because there is none yet. They are reasonable starting points and should be expected to move once §12's metrics have something in them. This is why they are config, not constants.

**The riskiest decision is one-session-at-a-time.** It makes session lifecycle the throughput ceiling for the whole product. A user can be locked out for hours by a partner who ghosts. The mitigations — the engagement-scaled silence threshold and the instant leave button — are the only ways out, which makes them load-bearing rather than nice-to-have.

If it proves too punishing in practice, the fallback is already sketched: **one blind session, unlimited revealed ones.** The scarcity that matters is the pre-reveal chat; once both people have accepted and revealed, the thread is a normal chat and need not block anything. That changes only the gateway's join-time validation — pooling and the engine are untouched.

**Secondary risks worth watching:**

- *Payload growth.* Each new vector category adds ~1.7 KB per user to every `MGET`. Eight categories is fine; twenty would not be.
- *Hex density.* The batch cap defers newer users, which is fair, but a hex that consistently exceeds 500 means some users never reach the front. Claim contention rate is the early warning.
- *Greedy quality.* 5–10% below optimal is an estimate, not a measurement. The raw-vs-effective score distribution will reveal whether it matters.

---

# Appendix A — Decision Register

Every architectural decision with the alternative it displaced.

### Storage & topology

| # | Decision | Rejected | § |
|---|---|---|---|
| 1 | Redis as shared store; keys derived as `f(lat,lng) → h3 → key` | In-process hashmap — stateful, invisible to the engine | 2 |
| 2 | Pooling and engine as separate deployables sharing only Redis | Merged stateful matchmaker — needs consistent-hash sharding, loses queue on restart | 2 |
| 3 | Pooling holds **no** Postgres connection | Direct DB reads — breaks the zero-DB property | 2.1 |
| 4 | Redis without AOF; all Redis state reconstructible | AOF on everything; two Redis instances | 3.2 |
| 5 | `session_expiry` rebuilt from Postgres on boot | Durable Redis — the one key whose loss is not self-healing | 3.2 |
| 6 | Overnight queue as a Postgres table | Redis — the batch already queries Postgres, so a join is free | 14 |
| 7 | Redis Cluster deferred; hash-tag as escape hatch | Sharding now — a single node does 100k+ ops/sec | 3.6 |
| 31 | One Go module, two binaries | Separate modules — silent drift on shared types | 2.1 |
| 54 | Kafka, not RabbitMQ | RabbitMQ deletes on ack; telemetry wants a replayable log | 2.1 |

### Keys & payload

| # | Decision | Rejected | § |
|---|---|---|---|
| 8 | Self-contained JSON payload | User ID only — forces a DB lookup per candidate | 3.3 |
| 9 | `seen` = last 50 within 90 days | Bloom filter — costs exactness and deletability at n=50 | 3.3 |
| 10 | Permanent hard-reject list, separate | One combined list — explicit rejections must never re-form | 3.3 |
| 11 | `mm:work` as a due-time ZSET | Global `active_hexes` SET — hot key | 3 |
| 12 | Score from Redis `TIME` | App-server clock — instances drift | 3.1 |
| 13 | No demographic bucketing | `...:{gender}:{target}` — fragments sparse hexes | 13 |
| 51 | ZSET member is `user_id`; payload separate | Payload as member — `ZREM` needs exact bytes, re-attach is O(n) | 3.4 |
| 52 | `vectors` as an open map | Fixed struct — every new category forces a coordinated redeploy | 3.3 |
| 59 | Seven categories incl. `date_idea` and `affection` | Four structured traits only — subjective prompts are the higher signal pre-reveal | 3.3, 11.2 |
| 60 | Overnight enrollment carries the res-7 hex | A res-5 parent cell — pooling cannot derive one, and parent partitioning strands boundary pairs | 14.1 |
| 61 | `matched:{user_id}` key written at commit | Nothing — leaving `/pool/status` unable to ever report "matched", contradicting §5.1 | 5 step 8 |
| 53 | Reduced match vectors, 64–128 dims | Raw 1536-dim embeddings — ~20 KB per category per user | 3.5 |

### HTTP surface

| # | Decision | Rejected | § |
|---|---|---|---|
| 14 | SSE for the held connection | WebSocket — bidirectional framing for one-directional traffic | 4.6 |
| 15 | `/join` enqueues and streams in one request | POST-then-GET — a match in the gap publishes to no subscriber | 4.1 |
| 16 | `/join` idempotent; re-attach preserves `joined_at` | 409 on double join — resets position, restarts the ladder | 2.2 |
| 17 | Connection drop does not dequeue; `hb` TTL decides | Immediate dequeue — a rolling deploy drops every searcher | 2.2 |
| 18 | Drain window on SIGTERM, readiness fails first | Hard kill | 2.2 |
| 19 | No `/decision`; "exit" reuses `/leave` | A `choice` field — exit is identical to leaving | 4.1 |
| 20 | `/overnight` gated on `prompted:{user_id}` | Ungated — a user could skip the live search | 4.1 |
| 21 | RS256 in-service; `user_id` from `sub` | Trusting the gateway; HS256; body-supplied ID | 4.2 |

### Matching

| # | Decision | Rejected | § |
|---|---|---|---|
| 22 | H3 resolution 7 | Resolution 8 — a neighbourhood, not a dating radius | 1 |
| 23 | k-ring expansion at fixed resolution | Parent roll-up — strands pairs, expands non-radially | 1 |
| 24 | Batch every 15s, greedy descending | Continuous first-pair-above-threshold | 1 |
| 25 | Greedy descending solver | Hungarian O(N³) — ~10⁹ ops at N=1000 | 6.4 |
| 26 | Oldest N=500 per side per tick | Random or newest-first | 5 |
| 27 | Leased work items, no region pinning | Region-pinned workers — hot spots, manual rebalancing | 5 |
| 28 | Centre hex owns the claim | Evaluate from both centres — duplicate CPU | 5 |
| 29 | Atomic claim, non-atomic reads | Atomic cross-hex reads — impossible under Cluster | 5 |
| 30 | Attempt derived from ZSET score | Stored `INCR` counter — double-increments on normal events | 5.1 |
| 32 | Per-candidate distance penalty | Oscillating floor — cannot reorder a sorted list | 6.3 |
| 33 | Monotone decreasing floors | Rising floor on ring widen | 7 |
| 34 | Symmetry rule: both users' k must cover the distance | One-sided | 7 |
| 35 | Prompt fires on engine event, not wall clock | Timer in pooling — it cannot know when attempt 6 completed | 7 |
| 36 | Redis Pub/Sub for the engine → client nudge | Direct write; Kafka | 5.1 |
| 37 | Empty-queue check and `ZREM` in one Lua script | Two commands — a concurrent join orphans that user | 5 |
| 55 | One shared `PubSub` per instance | `Subscribe()` per user — exhausts `maxclients` | 5.1 |

### Product rules constraining matchmaking

| # | Decision | Rejected | § |
|---|---|---|---|
| 38 | Asynchronous sessions | Synchronous chat — required both users live | 1 |
| 39 | One session at a time, blocking | Multiple concurrent — dilutes the rejection penalty | 8 |
| 40 | Server-side cooldown, write-through cache | Client-enforced — a greyed-out button is not enforcement | 1, 10 |
| 41 | Cooldown falls on the causer only | Both parties — punishes someone for a decision they did not make | 9 |
| 42 | Free reject at (25 msgs **AND** 2h) **OR** 24h | Message count alone — 13 junk messages buys a free exit | 9 |
| 43 | Ghost ladder 24 / 48 / 72h in a 30-day window | Flat penalty — silence must never be cheaper than honesty | 9 |
| 44 | Silence anchors to session creation when no messages exist | Anchor to last message — undefined for zero-message sessions | 8.1 |
| 45 | Zero-message sessions penalize nobody | Tie-break by last message — nothing to compare | 8.1 |
| 46 | Overnight slot consumed at creation | Consumed at first open — leaves the slot ambiguous for hours | 14.2 |
| 47 | Overnight grace window = creation + 6h | 10 AM local — needs per-user timezones, breaks cross-zone pairs | 14.2 |
| 48 | Overnight location staleness accepted | Re-confirm — would require waking the client at 4 AM | 14 |
| 49 | Batch re-validates eligibility at 4 AM | Trust the queue entry — 5+ hours stale by execution | 14.2 |
| 50 | Overnight eviction via the `session-created` consumer | `ZREM` in the engine — it holds no Postgres connection | 14.2 |

### Delivery

| # | Decision | Rejected | § |
|---|---|---|---|
| 56 | Notification Service as a separate Kafka consumer group | A second topic — the engine would know its consumers | 5.2 |
| 57 | SSE for present users, push for absent ones | Kafka for the SSE nudge | 5.2 |
| 58 | `delivered:{session_id}` marker suppresses the push | Client-side / OS suppression — not portable | 5.3 |
