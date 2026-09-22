# System Architecture

**Scope:** The complete polyglot microservices architecture for the Real-Time Blind Matchmaking Platform — every service, every data store, every technology decision, and why each alternative was rejected.
**Status:** Reflects the current frozen design plus all architectural discussion from this thread, including a few items not yet formally written into the frozen spec (flagged explicitly below where that's the case).
**Companion documents:** `00_Dating_App_Algorithm_Selection_Guide.md`, `01_Building_Spatial_Pooling_Service.md`, `01a_Matchmaking_Design_Frozen_v1.md`, `01b_Technical_Specification_Real-Time_Blind_Matchmaking_Platform.md`, `02_MATCHMAKING_ALGORITHM_DESIGN.md`.

---

## 1. Service Topology

### 1.1 The seven services

| # | Service | Purpose | Tech Stack |
|---|---|---|---|
| 1 | **API Gateway** | Single client entry point: JWT auth, rate limiting, server-side cooldown check, active-session check, attaches user vectors before forwarding to Pooling | Spring Cloud Gateway |
| 2 | **User & Profile Core** | Manual profile CRUD, vector storage/retrieval, Anti-Catfish verification stub, consumes `match-rejected` and `chat-telemetry` events | Spring Boot (Java) |
| 3 | **AI Profile Builder (V2/Premium)** | Conversational LLM onboarding, structured trait extraction, subjective text embeddings — an ad-hoc service the user opts into, not a required path | Python (FastAPI) |
| 4 | **Spatial Pooling Service** | Stateless ingestion: takes lat/lng + vectors, derives the H3 hex, pushes the self-contained payload into the correct Redis queue, holds the client's live SSE connection | Golang + Gin |
| 5 | **Matching Engine** | Background worker pool: leases hexes, reads candidate pools, scores pairs, greedily assigns matches, fires `session-created` | Golang (worker pool, no web framework) |
| 6 | **Real-Time Chat Engine** | Manages async chat sessions, WebSocket delivery, message persistence, the reveal state machine, chat telemetry emission | Golang |
| 7 | **Moderation & Safety** | Asynchronously consumes the chat stream, runs dictionary + NLP toxicity checks, flags harassers | Python (FastAPI/Celery) |

### 1.2 Connection diagram

```
                                    [ Mobile Client ]
                                            │
                       ┌────────────────────┼─────────────────────┐
                       │ REST/HTTPS                                │ SSE (search) / WebSocket (chat)
                       ▼                                           ▼
            ┌─────────────────────┐                    ┌───────────────────────┐
            │    API Gateway       │                    │  Spatial Pooling Svc   │
            │ (Spring Cloud GW)    │──── join req ─────▶│      (Go / Gin)        │
            └──────────┬───────────┘   (vectors attached)└──────────┬─────────────┘
                       │                                            │ ZADD / SUBSCRIBE
           ┌───────────┼────────────┐                               ▼
           │ auth,     │ fetch      │                     ┌──────────────────┐
           │ cooldown, │ vectors    │                     │      Redis        │
           │ session   │            │                     │ (H3 queues, locks, │
           │ check     ▼            │                     │  pub/sub, cooldown)│
           │  ┌─────────────────┐   │                     └────────┬─────────┘
           │  │ User & Profile  │◀──┘                              │ lease / read / claim
           │  │ Core (Spring)   │                                  ▼
           │  └───────┬─────────┘                        ┌──────────────────────┐
           │          │ CRUD                              │   Matching Engine     │
           │          ▼                                   │   (Go worker pool)    │
           │  ┌─────────────────┐                          └──────────┬────────────┘
           │  │   PostgreSQL     │                                    │ session-created
           │  │ (pgvector/JSONB) │                                    ▼
           │  └─────────────────┘                          ┌──────────────────┐
           │          ▲                                    │   Apache Kafka    │
           │          │ profile-vectorized-event            │  (event backbone) │
           │  ┌─────────────────┐                          └────────┬───────────┘
           │  │ AI Profile Builder│                                 │ consumed by
           │  │  (FastAPI, V2)    │                                 ▼
           │  └─────────────────┘                          ┌──────────────────────┐
           │                                                │ Real-Time Chat Engine │
           │                                                │        (Go)           │
           │                                                └─────┬──────────┬───────┘
           │                                                       │ writes   │ telemetry +
           │                                                       ▼          │ moderation-stream
           │                                              ┌────────────────┐  ▼
           │                                              │ Apache Cassandra│ ┌───────────────────┐
           │                                              │  (chat log)     │ │ Moderation & Safety│
           │                                              └────────────────┘ │   (Python)          │
           │                                                                 └─────────┬───────────┘
           └─────────────────────────── user-flagged event ◀──────────────────────────┘
                        (bans in Postgres + kills the live WebSocket)
```

---

## 2. Data Architecture

### 2.1 PostgreSQL — the source of truth

```
users
  user_id              UUID            PRIMARY KEY
  gender               VARCHAR         -- indexed, Layer 1 hard filter
  target_gender        VARCHAR         -- indexed, Layer 1 hard filter
  age                  INT             -- indexed, Layer 1 hard filter
  is_verified           BOOLEAN         -- Anti-Catfish stub result
  cooldown_until        TIMESTAMPTZ     -- checked at gateway (cached in Redis, write-through)
  profile_attributes    JSONB           -- schemaless fields: cinema, books, travel, freeform tags
  ghost_count           INT             -- added per the penalty table (§9 of frozen design)
  ghost_window_start    TIMESTAMPTZ     -- rolling 30-day window for ghost escalation

user_vectors
  user_id                       UUID       FOREIGN KEY → users.user_id
  music_vector                  VECTOR     -- pgvector; genre, BPM, language clusters
  books_vector                  VECTOR     -- pgvector; genre, author, era
  travel_vector                 VECTOR     -- pgvector; beaches, mountains, cities, adventure
  cinema_vector                 VECTOR     -- pgvector; genre, language
  own_chat_style_vector         VECTOR     -- telemetry-derived: verbosity, sentiment, reply cadence, emoji density
  preferred_chat_style_vector   VECTOR     -- rolling average from historically accepted partners

matches
  match_id     UUID           PRIMARY KEY
  user_a_id    UUID
  user_b_id    UUID
  status       ENUM           -- ACTIVE, ACCEPTED, REJECTED, EXPIRED
  created_at   TIMESTAMPTZ
  closed_at    TIMESTAMPTZ
```

Deliberately **does not** store the user's real-time H3 index or location — location only matters at the instant of "Find Match," and is passed through as a transient payload rather than persisted, which is what makes zero-DB matchmaking possible (see §2.3).

### 2.2 Cassandra — chat log persistence

```sql
CREATE TABLE messages_by_match (
    match_id          uuid,
    bucket_date       text,
    message_id        timeuuid,
    sender_id         uuid,
    content           text,
    interaction_index int,
    PRIMARY KEY ((match_id, bucket_date), message_id)
) WITH CLUSTERING ORDER BY (message_id ASC);
```

**Partitioning strategy:** partition key is `(match_id, bucket_date)` — all messages for one chat, one day, land on the same node, giving fast sequential reads for "show me this conversation." `bucket_date` exists so a single, very long-running match doesn't grow one partition unboundedly large — Cassandra partitions have a soft practical size ceiling, and date-bucketing keeps each one bounded regardless of how long two people keep talking. Clustering by `message_id` (a `timeuuid`) keeps messages within a bucket in chronological order for cheap range reads.

### 2.3 Redis — ephemeral state and the matchmaking queues

| Key | Type | Purpose | Notes |
|---|---|---|---|
| `queue:h3:7:{hex}` | ZSET | The live matchmaking pool | Score = join time (from Redis `TIME`, never app-server clock, to avoid drift across pooling instances) |
| `mm:work` | ZSET | Registry of hexes needing a matching pass | Score = next-due timestamp; replaces a single hot `active_hexes` SET |
| `searching:{user_id}` | STRING | Join lock, `SET NX EX 900` | Atomic — prevents double-queueing without a check-then-act race |
| `hb:{user_id}` | STRING | Heartbeat, `EX 30` | Ghost-reaper evicts on expiry |
| `claim:{user_id}` | STRING | Pair claim, `SET NX EX 10` | Single-key, atomic even under Redis Cluster |
| `prompted:{user_id}` | STRING | Idempotency guard for the EXHAUSTED prompt, `SET NX EX 600` | Stops re-publishing the prompt every tick while the user decides |
| `maxk_seen:{user_id}` | STRING | Marks the user was actually evaluated at max k-ring | Gates the EXHAUSTED prompt so it never fires before the widest ring was truly tried |
| `notify:{user_id}` | Pub/Sub channel | Engine → the specific pooling instance holding that user's SSE stream | Fire-and-forget; Kafka is the durable record, this is just the low-latency nudge |
| `session_expiry` | ZSET | Timer wheel for the 48h forced-reveal and 72h cleanup | |
| `queue:overnight:h3:5:{hex}` | ZSET | Overnight batch pool, coarse resolution | Must be durable (AOF) — survives 8 hours and a deploy |
| `cooldown:{user_id}` | STRING | Cached `cooldown_until` | Write-through on rejection, not TTL-only lazy expiry |

**A correctness caveat on the ZSET payload design, raised in this thread but not yet folded into the frozen spec:** the queue payload (§2.4 below) as originally drafted was stored as the ZSET *member itself* — i.e., the full serialized JSON blob was the thing you `ZADD`ed and would later need to `ZREM`. This makes any operation that needs to remove a *specific* user from a queue (hierarchical roll-up, a cancel/exit endpoint, a match being claimed) fragile, because Redis ZSET removal requires the exact same bytes that were inserted. **Recommended fix:** use `user_id` as the ZSET member, and store the full payload separately in a Redis Hash (e.g. `payload:{user_id}` → JSON string). Roll-up, cancel, and match-pop then only ever need a `user_id`, which is stable. This does not appear in the tables above because it wasn't formally adopted in the frozen design at the time of writing — flagged here so it isn't lost.

### 2.4 Redis queue payload contract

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

A `null` vector means "no data for this category" and drives the dynamic weight normalization (see `02_MATCHMAKING_ALGORITHM_DESIGN.md` §2.2). `seen` is time-windowed (90 days) and count-capped (50 most recent), sent as raw 16-byte UUIDs rather than 36-character strings — roughly 800 bytes for the full list. This is the artifact that makes **zero-DB matchmaking** possible: the Matching Engine never touches Postgres, because everything it needs is already sitting in this payload.

### 2.5 Kafka — the event backbone

| Topic | Producer | Consumer(s) | Carries |
|---|---|---|---|
| `session-created` | Matching Engine | Real-Time Chat Engine | A formed match — durable record that triggers WebSocket/session setup |
| `match-rejected` | Real-Time Chat Engine | User & Profile Core | Identity of the **rejecter** (not just the pair — needed to apply the cooldown only to the rejecting party, per the 24h-cooldown deviation) |
| `chat-telemetry` | Real-Time Chat Engine | User & Profile Core | Per-message metadata: length, response delay, emoji density — consumed in batches to update `own_chat_style_vector` |
| `chat-moderation-stream` | Real-Time Chat Engine | Moderation & Safety | A copy of every raw message, for async dictionary + NLP toxicity analysis |
| `user-flagged` | Moderation & Safety | User & Profile Core, Real-Time Chat Engine | Emitted when harassment is detected; consumed twice — once to ban in Postgres, once to kill the live WebSocket |

**Why Kafka rather than "just call the other service directly":** every one of these topics carries work that must happen *because of* an event but does not need to happen *synchronously with* it. The live chat path never waits on a moderation verdict, a vector recalculation, or a cooldown write — those all happen a beat later, off to the side, and Kafka guarantees they eventually happen even if a consumer crashes mid-batch and needs to replay from its last committed offset. This is a durability guarantee Redis Pub/Sub (used only for `notify:{user_id}`) explicitly does not provide — a missed Pub/Sub message is just gone, which is fine for a low-latency nudge with a polling fallback, but not acceptable for "did this user's ban actually get applied."

**A gap raised in this thread but not yet in the frozen spec:** `chat-telemetry` and `chat-moderation-stream` should be **partitioned by `match_id`**, not left on Kafka's default partitioning. Without this, two different consumer instances could process messages from the same match out of order — which breaks both the chat-style exponential moving average (order matters for a moving average) and the moderation model's ability to use recent message history as context.

---

## 3. Technology Choices

**Why Go for Pooling, Matching, and Chat.** All three services share the same underlying requirement: extremely high concurrency with a tiny per-unit memory footprint, and Go's goroutines are purpose-built for exactly that. A goroutine costs kilobytes, not the megabytes-per-thread a JVM thread-per-connection model costs — which matters enormously for the Chat Engine holding hundreds of thousands of simultaneous WebSocket connections, and matters again for the Matching Engine's worker pool concurrently processing many independent hex queues without needing one OS thread per hex. Go's garbage collector is also tuned for low-latency, short pauses, rather than the JVM's occasional "stop-the-world" pauses — which is a real concern for real-time chat, where even a 200ms GC pause is a noticeable, dropped-feeling hiccup.

**Why Spring Boot for User & Profile Core.** This service is CRUD-heavy, transactional (profile updates, verification stub, cooldown writes need ACID guarantees), and benefits from Java's mature ecosystem for exactly that kind of workload — ORM tooling, transaction management, and Spring's request-per-thread model is a perfectly reasonable fit for I/O patterns that are comparatively low-concurrency and low-frequency compared to the chat or matching paths.

**Why FastAPI for the LLM/AI Profile Builder.** Python is where the AI/LLM ecosystem actually lives first — Pydantic and libraries like `instructor` let you enforce structured JSON output from an LLM with automatic retry on validation failure, with far less boilerplate than the equivalent in Java. FastAPI's native `async`/`await` is also a strong match for this service's actual bottleneck: LLM API calls are slow (1–5 seconds) and I/O-bound, so a single lightweight instance can hold many concurrent, waiting LLM requests without burning threads the way a blocking framework would.

**Why PostgreSQL over a NoSQL store for users.** Three specific features drove this: `pgvector` lets the database itself compute cosine distance rather than shipping thousands of rows to an application server to do the math; ACID compliance is genuinely needed for cooldown and Elo-adjacent (now chat-style) state where a partial or duplicated write would be a real product bug; and `JSONB` gives the schemaless, user-defined profile fields a home without needing a second database just for that.

**Why Cassandra for chat logs specifically (and not Postgres for everything).** Chat data is write-heavy, high-volume, and largely append-only — exactly the profile Cassandra is built for. Relational databases handle millions of chat rows fine at small scale, but a relational engine's write path (indexes, constraints, transaction logs) becomes the bottleneck well before a wide-column store's does at genuine scale. The system deliberately keeps Postgres and Cassandra separate rather than one store for everything, so that a spike in chat volume can't degrade the relational queries (cooldowns, vector fetches) that the rest of the system depends on.

**Why Redis for the matchmaking queues.** The queue is checked and mutated continuously — sorting by join time, scanning for candidates, atomic claims — many times per second, per hex, across potentially hundreds of active hexes. Running that pattern against a disk-backed SQL database (`SELECT ... WHERE searching = true`, re-run every tick) would bottleneck almost immediately. Redis's Sorted Sets give ordering (by join time) and O(log N) membership operations natively, in memory, which is exactly the primitive this workload needs.

**Why Kafka for events.** Kafka specifically buys durability and replay: a consumer that crashes mid-batch resumes from its last committed offset rather than losing the events that arrived while it was down. That guarantee matters here because several consumers (cooldown writes, bans, chat-style vector updates) are things you cannot afford to silently lose, even though they don't need to happen instantly.

---

## 4. Rejected Alternatives

**Why NOT Spring Boot for the Chat Service.** Explicitly considered and rejected. Spring Boot *can* run WebSockets (via Spring WebSockets or STOMP), but the traditional thread-per-connection model means every open WebSocket connection holds an OS thread, even while idle — at 50,000 concurrent chatters, that's an enormous, mostly-wasted memory and CPU footprint. Go's goroutines are lightweight, user-space, and cost kilobytes rather than megabytes per connection, so a single cheap server instance can hold hundreds of thousands of connections. JVM GC pauses are the second reason: a "stop-the-world" pause of even 200ms shows up as dropped or delayed WebSocket frames in a real-time chat, which Go's low-latency-tuned collector largely avoids.

**Why NOT Elasticsearch for the Matching Engine.** This wasn't explicitly discussed earlier in the thread, so here's the reasoning directly: Elasticsearch is excellent at full-text search and approximate nearest-neighbor vector search over large, relatively static corpora, but the matching workload here is neither — it's a small, extremely short-lived, constantly-churning pool (users join and leave within seconds to minutes) that needs synchronous, atomic claim semantics (only one worker may ever pair a given user) on top of the similarity search. Elasticsearch has no native primitive for "atomically claim this document so no other process can also claim it," which is the actual bottleneck operation here — you'd end up bolting a separate locking layer (probably Redis) on top of it anyway, at which point you're paying for two systems to do the job Redis's ZSETs plus a small Lua script already do alone, with none of the added operational complexity of running and tuning an Elasticsearch cluster for a workload it wasn't really designed around (transient documents, sub-second churn).

**Why NOT MongoDB for everything.** Also not explicitly discussed earlier — reasoning here: a single "use MongoDB for everything" store would have to serve three genuinely different access patterns at once — ACID-sensitive relational state (cooldowns, verification flags) where a document model buys nothing and loses transactional guarantees across related documents; native vector similarity search, which MongoDB has added but which is a bolt-on rather than the deeply integrated `pgvector` extension Postgres offers; and extremely high-throughput, append-only writes (chat), which is Cassandra's specific strength and an area where MongoDB's write path (with its document validation and index maintenance) is comparatively heavier. Using one database for three workloads with conflicting requirements tends to mean tuning it well for one and poorly for the other two — the polyglot-persistence approach (Postgres + Cassandra + Redis) accepts more operational surface area in exchange for each store doing the one thing it's actually best at.

**Why NOT WebSocket for the Spatial Pooling Service's held connection (Server-Sent Events instead).** This one *was* explicitly decided in the frozen design and is worth surfacing here as a rejected alternative rather than leaving it buried in a different document: the traffic between the pooling service and a searching client is genuinely one-directional — the server pushes `MATCH` or `EXHAUSTED` events; the client's own actions (choosing overnight, exiting, sending a heartbeat) are ordinary POST requests, not messages that need to flow back over the same channel. SSE (`text/event-stream`) is plain HTTP, so it needs no upgrade handshake, traverses ordinary proxies without special handling, and reconnects automatically in most clients — all for free, without pulling in a WebSocket library (`gorilla/websocket`) and writing a bidirectional frame loop to carry traffic that only ever flows one way. The trade-off: SSE has no protocol-level ping/pong, so liveness has to be tracked explicitly via a heartbeat endpoint plus TCP disconnect detection, and SSE over HTTP/1.1 counts against a browser's connection-per-origin cap — irrelevant for a native mobile client, but worth knowing if a web client is ever built.

**Why NOT the Hungarian algorithm for every matching tick.** Covered in depth in `02_MATCHMAKING_ALGORITHM_DESIGN.md` §2.3 and §5.3 — summarized here for completeness: O(N³) doesn't fit a 15-second tick budget at realistic batch sizes, so greedy descending is used live, with Hungarian reserved for the overnight batch where there's no latency pressure.

---

## 5. Dependencies Between Services

| From | To | Mechanism | Data contract |
|---|---|---|---|
| Client | API Gateway | REST/HTTPS, SSE (search), WebSocket (chat) | Login/JWT, `/pool/join {lat, lng}`, chat frames |
| API Gateway | User & Profile Core | Internal REST | Fetches vectors + cooldown state to attach to the join request |
| API Gateway | Spatial Pooling Service | Internal REST | Forwards the fully-assembled matchmaking request (§2.4 payload) |
| Spatial Pooling Service | Redis | Direct client (`go-redis`) | ZADD to `queue:h3:7:{hex}`, `SET searching:{user_id}`, SSE subscription to `notify:{user_id}` |
| Matching Engine | Redis | Direct client | Leases `mm:work`, reads candidate ZSETs, claims via `claim:{user_id}` |
| Matching Engine | Kafka | Producer | Emits `session-created` on every formed pair |
| Real-Time Chat Engine | Kafka | Consumer + Producer | Consumes `session-created`; produces `chat-telemetry`, `chat-moderation-stream`, `match-rejected` |
| Real-Time Chat Engine | Cassandra | Direct client | Writes every message to `messages_by_match` |
| Real-Time Chat Engine | Redis | Pub/Sub | Cross-instance message routing when sender/recipient are on different chat-server instances |
| User & Profile Core | PostgreSQL | Direct client (JPA/JDBC) | All persistent reads/writes |
| User & Profile Core | Kafka | Consumer | Consumes `match-rejected` (writes cooldown), `chat-telemetry` (updates chat-style vector), `user-flagged` (bans) |
| AI Profile Builder | User & Profile Core | Internal REST/gRPC | Forwards the extracted, embedded profile payload for persistence — this service never writes to Postgres directly |
| Moderation & Safety | Kafka | Consumer + Producer | Consumes `chat-moderation-stream`; produces `user-flagged` |

**A dependency-shaped risk raised in this thread but not yet resolved in the frozen design:** when `match-created`/`session-created` fires, something has to know *which specific Chat Engine instance* is holding a given user's live WebSocket connection, so the notification can be routed rather than broadcast to every instance and filtered. The frozen design already solves this exact problem for the *pooling* service via `notify:{user_id}` Pub/Sub — the same pattern (a `presence:{user_id} → instance_id` key) is the natural extension for the Chat Engine, but it isn't explicitly written into the spec yet.

---

## 5.1 Authentication: one issuer, local verification

**Decided 2026-09-22.** A single Auth Service issues JWTs for every microservice. It is **built after matchmaking is complete**, and it will expose a **JWKS endpoint** rather than distributing a static public-key file.

### Why this adds no per-request latency

The Auth Service **issues** tokens; it is never called to **validate** one. RS256 is asymmetric: the Auth Service holds the private key and signs at login, and every other service holds only the public key and verifies locally, in-process. There is no network hop on the verification path, and the Auth Service being down does not stop any other service verifying the tokens it already issued.

Measured on the development machine (Go `crypto/rsa`):

| Operation | Cost |
|---|---|
| RS256-2048 **verify** | **~37 µs** |
| RS256-2048 sign | ~1,150 µs |
| RS256-4096 verify | ~343 µs |

Verification is ~31× cheaper than signing, and the asymmetry points the right way — sign once per login, verify on every request. For scale, a local Redis round trip is ~200 µs–1 ms, so verification costs roughly 5–20% of a single Redis call. It will not be visible in the latency budget, even with pooling verifying independently of the gateway (04 §4.2), which is two verifications and still under 80 µs.

Use 2048-bit. 4096 is ~9× slower to verify for no threat-model benefit here.

**The alternative that WOULD cost latency — and is rejected:** OAuth2 token introspection (RFC 7662), where the resource server calls the auth server to validate each token. That is a network round trip per request (typically 1–20 ms) and a far worse failure mode, since auth being down would take every service down with it.

### JWKS rather than a static key file

`JWT_PUBLIC_KEY_PATH` (04 §11.1) reads the public key from a mounted file. That works, but rotating the signing key then requires redeploying every service. A JWKS endpoint, fetched at boot and refreshed on an interval, supports rotation without redeploys — and because the fetch is per-interval rather than per-request, it still adds nothing to the request path.

**Migration note:** `matchmaking/internal/auth.LoadPublicKey(path string)` is file-based by design for now. When the Auth Service exists, it needs a sibling loader (or a small `KeyProvider` interface with file and JWKS implementations) plus a cache with a refresh ticker. Planned, not a surprise.

### The real cost is revocation, not latency — DECIDED: Redis blocklist

A JWT is valid until its `exp` and **cannot be un-issued**. Ban a user and their existing token keeps working until it expires.

This matters here specifically because `user-flagged → ban` is a real flow (see `05_PROFILE_AND_MODERATION.md` §4.3). Without a revocation mechanism a banned user's token would stay valid, so the ban would not take effect at the gateway until expiry. The Chat Engine forcibly closing their WebSocket covers the live session, but nothing would stop them re-queueing or reconnecting on a new request.

Two mitigations were weighed:

1. **Short `exp` (5–15 min) plus refresh tokens.** Bounds the blast radius without any new lookup, but a banned user still has up to the `exp` window to act, and issuing/rotating refresh tokens is more moving parts.
2. **A revocation blocklist in Redis.** Exact — the ban bites on the very next request — and reintroduces a per-request lookup in principle.

**Decided 2026-09-22 (Anvesh): option 2, the Redis blocklist.** The lookup cost that would normally count against it is already paid: the gateway *already* performs a per-request Redis read — the `cooldown:{user_id}` write-through cache (§2.3, and 04 §10) — so the revocation check rides along in that same lookup at essentially zero marginal cost. `user-flagged` (§2.5) is what writes the block entry, consumed by User & Profile Core alongside the existing ban write. The Chat Engine's forced WebSocket close remains the mechanism for the *live* session; the blocklist is what stops the *next* request or reconnect attempt.

**Not a gap in matchmaking.** Pooling correctly treats a structurally valid, unexpired token as valid; enforcing bans is the gateway's and User Core's job.

---

## 6. Scalability Model

**Geographic sharding via H3.** The core scaling idea: because matching is naturally local (nobody searching in Guwahati needs to be compared against someone in Bhopal), the entire matchmaking workload decomposes into independent, geography-keyed partitions. Every Redis key and every worker's unit of work is `f(lat, lng) → H3 hex → key` — a pure function, with no shared state and no coordination needed between hexes.

**Lazy queue instantiation.** A queue (`queue:h3:7:{hex}`) only exists once at least one person has joined it, and Redis deletes the key automatically once it empties. This avoids the naive failure mode of pre-creating a queue for every hex on Earth, which would waste memory on millions of permanently-empty queues.

**Worker pool, not one-worker-per-hex.** The Matching Engine does not dedicate a server or thread to each hex — that would be enormously wasteful given how many hexes exist versus how many are actually active at once. Instead, a small pool of worker goroutines continuously leases whichever hexes currently have work (`ZRANGEBYSCORE mm:work -inf now`), processes one, and moves to the next. Because leases expire (rather than requiring explicit release), a crashed worker's hex is automatically picked up by another worker on the next poll — there's no leader election, no manual rebalancing on deploy, and no hot spots from region-pinning a worker to a fixed set of hexes.

**Per-hex throughput ceiling.** Because the scoring step is O(N²) within a single hex (comparing every candidate against every other), the practical cap on a *single* worker thread processing a *single* hex is roughly 3,000–5,000 simultaneously-searching users (yielding ~12.5 million comparisons, taking roughly 0.6–1.2 seconds — still comfortably inside the 15-second tick). In practice, most hexes will hold 10–100 concurrent searchers, so this ceiling is a safety margin rather than an expected operating point. If a single hex genuinely exceeds it (e.g. a packed festival or campus on a Friday night), the fix is horizontal — more workers in the pool, not a bigger single-hex budget — since the worker pool already spreads hexes across many goroutines and, beyond a point, many machines.

**All three Go services scale statelessly and horizontally.** Pooling, Matching, and Chat are all designed so that any instance can serve any request — killing an instance loses nothing, because there's no in-memory state that isn't either derivable from its inputs or already durably stored in Redis/Kafka/Cassandra. This is what makes them safe to autoscale behind a load balancer during predictable peak windows (e.g. Friday evenings) without a warm-up or state-migration cost.

**A cooldown-check design note relevant to scaling:** cooldown enforcement is currently a client-side, greyed-out-button mechanism — cheap, but bypassable by anyone hitting the API directly. A middle ground that preserves the zero-DB philosophy at the hot path: the Gateway checks the cached `cooldown:{user_id}` Redis key (already present in the key design, §2.3) rather than falling all the way through to Postgres, giving real server-side enforcement without reintroducing a database read into the matchmaking hot path.

---

## 7. Not In Scope (V1)

Per the frozen design's explicit deferral list, plus reasoning on why and when each would be revisited:

| Deferred item | Why deferred | When to add it |
|---|---|---|
| **LLM Profile Builder going live** (FastAPI service exists in the architecture but the feature itself is V2/premium) | Manual profile creation covers the core product; conversational onboarding is a UX enhancement, not a blocking dependency for launch | Once there's a premium tier to gate it behind, or once manual-onboarding drop-off data justifies the investment |
| **ML-based catfish verification** | The stub (`/verify` returning `true` unconditionally) is enough to prove the architecture; a real biometric/gender-verification model is a separate, substantial ML project | Once user-reported catfishing incidents (or growth into a trust-sensitive market) justify the investment |
| **NLP moderation service going live** (architecture exists; not yet built) | Needs real chat volume to tune a toxicity classifier against; building it before there's data to validate against risks either a too-strict model that over-flags, or a too-loose one that misses real harassment | As soon as there's a meaningful volume of real chat logs to validate a classifier against — this one has real safety stakes and shouldn't wait indefinitely |
| **Redis Cluster + hash tags** | A single Redis node handles 100k+ ops/sec, comfortably above V1's expected load; the claim protocol (§4/§5 of the matching design) needs no cross-key atomicity, so clustering adds operational complexity without a matching benefit yet | When a single node's throughput or memory genuinely becomes the bottleneck — at which point the empty-queue-delete race (the one place that needs `queue:h3:7:{hex}` and `mm:work` in the same slot) needs to be hash-tagged |
| **Hungarian solver for live matching** | O(N³) doesn't fit the 15-second tick budget at realistic batch sizes; greedy gets within 5–10% of optimal at a fraction of the cost | Only if the "raw vs. effective score distribution" and match-rate metrics (§7 of the matching design doc) show greedy is leaving real quality on the table |
| **Bloom filters for the `seen` list** | At a 50-entry cap, a bloom filter saves a few hundred bytes and costs exactness, deletability, and readability — not worth it at this scale | If the rolling window ever needs to grow past roughly 100k entries per user, which isn't currently anticipated |
| **Demographic bucketing in the queue key** (e.g. `queue:h3:7:{hex}:{gender}:{target}`) | Explicitly considered and rejected, not merely postponed: it fragments sparse hexes (a small-town pool of 6 searchers would split into 4 near-empty sub-queues) and gets awkward past binary orientation models | Unlikely to be revisited — the batch cap plus an in-memory hard filter already does this job without fragmenting the key space; noted mainly because key formats are painful to migrate later |
| **Chronic-ghost throttling beyond the existing escalation ladder** | The current 24h/48h/72h ghost-cooldown escalation (§9 of the frozen design) is a reasonable first defense; anything more (e.g. permanent bans, shadow-deprioritization) needs real ghost-rate data first | Once the ghost-rate-per-user metric (§7 of the matching design) shows the existing ladder isn't discouraging repeat offenders |

**Two additional items surfaced in this thread's discussion, not part of the frozen deferral list but arguably belonging in it:**
- **Atomic roll-up vs. claim race resolution** (a Lua script/transaction to prevent a user being simultaneously rolled-up and claimed) — this is a correctness gap in the current design, not a scope decision, and should be resolved before roll-up is implemented rather than deferred.
- **A `presence:{user_id} → instance_id` registry for the Chat Engine** (§5 above) — a straightforward addition, likely worth building alongside the Chat Engine itself rather than deferring, since retrofitting message routing after the fact is more disruptive than including it from the start.

---

*This document reflects the complete architectural state of the system as discussed across this thread. For the matching algorithm's internal logic (scoring, timing, edge cases), see `02_MATCHMAKING_ALGORITHM_DESIGN.md`. For the original, still-partially-valid system-wide spec (superseded in places by `01a_Matchmaking_Design_Frozen_v1.md`), see `01b_Technical_Specification_Real-Time_Blind_Matchmaking_Platform.md`.*
