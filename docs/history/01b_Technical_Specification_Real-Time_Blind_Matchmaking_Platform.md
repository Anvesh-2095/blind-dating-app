<<<<<<< HEAD:Proposal+Architechture.MD
# System Architecture & Technical Specification v2
## Real-Time Blind Matchmaking Platform

**Status:** Draft for review
**Supersedes:** Architecture & Technical Specification v1
**Last updated:** 2026-08-23

---

## 0. How to read this document

This is a revision of the v1 specification. It keeps the architectural ideas that were sound — anonymous matching on multidimensional trait vectors, spatial pooling via H3, zero-database matchmaking state in Redis, a dedicated high-concurrency chat engine — and corrects a set of defects found during review.

Every correction is traceable. Section 2 is a findings register listing what was wrong in v1, its severity, and the section that fixes it. If you have read v1, you can read section 2 and then jump only to the sections it references. §14.4 summarises the changes in prose.

Every numeric constant in this document — thresholds, weights, timers, budgets — is a starting value to be moved by data, not a derived truth. §14.2 lists the principal ones as configuration fields; the rest belong in the same struct as they are implemented.

---

## 1. Executive Summary

A synchronous, real-time blind dating platform. Users are matched on multidimensional trait vectors (music, books, travel, cinema) plus a learned conversational-style vector, and are placed together in an anonymous chat room. Photos, names and detailed bios stay locked until an interaction threshold is met, at which point both users are prompted to mutually reveal.

Three properties define the system:

1. **Anonymity is structural, not cosmetic.** Real user identifiers never cross the WebSocket boundary. Each participant has a per-conversation `participant_id` and an alias. Identity resolution happens server-side, gated by reveal state.
2. **Matchmaking holds no database state.** Location, queue membership and candidate payloads live only in Redis with TTLs. PostgreSQL stores durable identity and preference data and is never written on the matchmaking hot path.
3. **Message durability is decoupled from message delivery.** The WebSocket is a fast path. The message store is the source of truth. A dropped frame is recovered by a cursor-based sync, not by socket-level guarantees.

The platform is specified here in two topologies: a **lean v1** that ships, and a **target topology** it decomposes into once traffic justifies the operational cost. The architectural seams are identical in both; only the number of network hops differs.

---

## 2. Findings register: what changed from v1

| # | Finding | Severity | Fixed in |
|:--|:--------|:---------|:---------|
| F1 | Scoring formula rewards sparse profiles — a pair sharing one category outranks a pair sharing five | **Critical** | §6.3 |
| F2 | Score denominator can be zero when users share no categories, producing `NaN` | **Critical** | §6.3 |
| F3 | No atomic claim on queue pop — two workers can match the same user into two rooms | **Critical** | §6.5 |
| F4 | Redis ZSET used the JSON payload as the member, making removal and updates impossible | High | §5.3 |
| F5 | H3 resolution 8 (~0.74 km²) is far too fine for realistic dater density; near-universal roll-up, ~90s to first match | High | §6.1 |
| F6 | No neighbour-cell search — users on opposite sides of a hex boundary never meet | High | §6.1 |
| F7 | O(N²) capacity claim (5,000 users, ~1s) only holds for very low-dimensional vectors; contradicts the pgvector/LLM-embedding description | High | §6.6 |
| F8 | Cooldown described as client-enforced in the summary and gateway-enforced in the topology; only the latter is real | High | §9 |
| F9 | 24-hour cooldown applied to the rejected user punishes someone who did nothing | High | §9 |
| F10 | Automated ban from an NLP toxicity classifier with no human review; high false-positive risk, especially for Hinglish and code-mixed text | **Critical** | §8 |
| F11 | All moderation is asynchronous, so harmful messages are delivered before any action | High | §8.1 |
| F12 | Cassandra partitioned by `match_id` alone — unbounded partition growth | High | §5.2 |
| F13 | `is_verified` set to `true` by a stub, so downstream code trusts a meaningless flag | High | §8.5 |
| F14 | No age verification specified | **Critical** | §8.4 |
| F15 | No user-initiated report or block flow | **Critical** | §8.2 |
| F16 | No reconnect/sync — mobile clients silently lose messages | High | §7.5 |
| F17 | No repeat-match prevention; the same pair can be rematched immediately | Medium | §6.7 |
| F18 | Reveal threshold ("25 total messages") is trivially gamed | Medium | §7.7 |
| F19 | `preferred_chat_style_vector` has no meaningful signal for months given accept frequency | Medium | §6.3 |
| F20 | No data retention, erasure or DPDP compliance model; raw messages persisted to Kafka | High | §10 |
| F21 | Binary gender model will require schema rework | Low | §5.1 |
| F22 | Seven services / three languages / four datastores before first user; operational surface dominates delivery risk | High | §4 |

---

## 3. Architectural principles

These are the rules that the rest of the document follows. Where a later decision looks arbitrary, it is usually one of these being applied.

**P1 — Identity never reaches the wire.** The chat protocol carries `participant_id`, never `user_id`. If a client can extract a stable cross-conversation identifier, anonymity has failed.

**P2 — The store interface is the lowest common denominator.** All chat persistence goes through Go interfaces whose method set is expressible in Cassandra. No JOINs, no `OFFSET`, no `COUNT(*)`, no cross-table transactions. This is what makes the Postgres→Cassandra migration a swap rather than a rewrite (§5.2).

**P3 — Durable state is the source of truth; sockets are an optimisation.** Every real-time delivery is recoverable from the store via cursor sync.

**P4 — Ephemeral state never touches a durable store.** Location, presence, typing indicators and queue membership live in Redis with TTLs. This is what makes "zero-database matchmaking" true, and it is also the strongest privacy property in the system — raw GPS is never persisted anywhere.

**P5 — Seams before services.** Every boundary in the target topology exists as a package boundary from day one, enforced by lint rules. Promotion to a network hop is a deployment decision, not a redesign.

**P6 — Safety-critical paths are synchronous.** Anything that must prevent harm rather than record it runs inline, before delivery.

---

## 4. Service topology

### 4.1 Why the launch topology is smaller than v1's (F22)

The v1 spec proposed seven services across three languages with PostgreSQL, Cassandra, Redis and Kafka. Every individual choice was defensible; the aggregate is a platform requiring roughly 10–15 engineers to operate, and the operational surface would consume the effort that determines whether the product works at all — which is matching quality, not topology.

This is the highest-severity *delivery* risk in v1, as distinct from the correctness risks in §6 and the safety risks in §8. Nothing below is wrong; there is simply too much of it to build and run before knowing whether anyone wants the product.

The decomposition below preserves every seam while collapsing the deployment count. Each row's "promote when" column is the actual trigger for extraction.

### 4.2 Launch topology

| Service | Stack | Responsibilities | Promote when |
|:--|:--|:--|:--|
| **Gateway** | Spring Cloud Gateway | TLS termination, JWT verification, rate limiting, cooldown enforcement, WS ticket issuance | — |
| **Identity Core** | Spring Boot (Java) | Profile CRUD, vector persistence, age & identity verification, ban enforcement, cooldown writes, telemetry consumption | — |
| **Realtime Core** | Go (single binary, three internal modules) | `pooling` — GPS→H3 ingestion; `matching` — worker pool, scoring, claim protocol; `chat` — WebSocket server, reveal state machine, inline safety filter | Split `chat` out first, at sustained >20k concurrent sockets |
| **Safety Worker** | Python (FastAPI + worker) | Async NLP toxicity and harassment classification, human review queue API | Already separate — it is the only genuinely different runtime need |

Datastores at launch: **PostgreSQL** (identity, vectors, chat messages, moderation records) and **Redis** (queues, ephemeral state, event streams).

Deferred: Kafka (Redis Streams covers launch event volume), Cassandra (§5.2 makes the swap cheap when it is needed), the AI Profile Builder (a premium add-on with no bearing on core mechanics).

### 4.3 Target topology

The v1 seven-service split, reached by promotion rather than by initial build:

```
                        ┌──────────────┐
   mobile / web ────────│   Gateway    │  JWT, rate limit, cooldown gate
                        └──────┬───────┘
                    ┌──────────┼──────────┐
                    │          │          │
            ┌───────▼──┐  ┌────▼─────┐  ┌─▼──────────┐
            │ Identity │  │ Spatial  │  │ AI Profile │
            │   Core   │  │ Pooling  │  │  Builder   │
            │ (Spring) │  │   (Go)   │  │ (FastAPI)  │
            └────┬─────┘  └────┬─────┘  └────────────┘
                 │             │
           ┌─────▼─────┐  ┌────▼─────────┐
           │ PostgreSQL│  │    Redis     │
           │ +pgvector │  │ queues/ephem │
           └───────────┘  └────┬─────────┘
                               │
                        ┌──────▼───────┐
                        │   Matching   │
                        │  Engine (Go) │
                        └──────┬───────┘
                               │ match.created
                        ┌──────▼───────┐      ┌──────────────┐
                        │  Chat Engine │─────▶│ Safety Worker│
                        │     (Go)     │      │  (Python)    │
                        └──────┬───────┘      └──────┬───────┘
                               │                     │
                        ┌──────▼───────┐      ┌──────▼───────┐
                        │  Cassandra   │      │ Review queue │
                        │  (messages)  │      │  (human)     │
                        └──────────────┘      └──────────────┘
```

### 4.4 What moves between them

The event bus abstraction is identical in both topologies — only the transport changes (Redis Streams → Kafka).

| Event | Producer | Consumers | Purpose |
|:--|:--|:--|:--|
| `match.created` | Matching Engine | Chat Engine | Open the conversation and admit both participants |
| `match.rejected` | Chat Engine | Identity Core | Apply cooldown, record the pair in the seen-set |
| `match.revealed` | Chat Engine | Identity Core | Recalibrate `preferred_chat_style_vector` |
| `chat.telemetry` | Chat Engine | Identity Core | Update `own_chat_style_vector` (aggregated metadata only, never message text) |
| `moderation.candidate` | Chat Engine | Safety Worker | Messages that passed the inline filter but need NLP evaluation |
| `moderation.verdict` | Safety Worker | Chat Engine, Identity Core | Quarantine a conversation, enqueue human review, or clear |
| `user.banned` | Identity Core | Chat Engine | Force-terminate all sockets for the user |

**Note on `moderation.candidate`:** this is the only topic carrying message text. Its retention is set to 24 hours and it is excluded from long-term archival (§10.2).

---

## 5. Data architecture

### 5.1 PostgreSQL — durable identity

PostgreSQL holds permanent user data and vectors. It holds **no location data and no queue state**, which is what keeps it off the matchmaking hot path.

```sql
CREATE TABLE users (
    user_id            uuid PRIMARY KEY,
    phone_hash         bytea NOT NULL UNIQUE,      -- salted; raw number never stored
    created_at         timestamptz NOT NULL,

    -- Demographics
    date_of_birth      date NOT NULL,              -- DOB, not age: age is derived
    gender             text NOT NULL,              -- open vocabulary, not an enum (F21)
    seeking            text[] NOT NULL,            -- multi-select (F21)

    -- Verification (F13)
    age_verified_at    timestamptz,                -- NULL until a real check passes
    identity_verified_at timestamptz,              -- NULL until liveness check passes
    verification_method text,

    -- Enforcement
    banned_at          timestamptz,
    ban_reason         text,
    cooldown_until     timestamptz,

    profile_attributes jsonb NOT NULL DEFAULT '{}'
);

CREATE INDEX users_active_idx ON users (gender, banned_at)
    WHERE banned_at IS NULL;
```

Three deliberate choices:

- **`date_of_birth`, not `age`.** Age is derived at query time. Storing an integer means it silently goes stale and there is no way to audit an age claim later.
- **`age_verified_at` and `identity_verified_at` are nullable timestamps, not booleans, and default to NULL.** A stub must not be able to mark a user verified (F13). The UI renders a verification badge only when the timestamp is non-null *and* `verification_method` is in the trusted set. A `NOT NULL DEFAULT false` boolean set by a stub is worse than having no column, because downstream code learns to trust it.
- **`seeking text[]` and open-vocabulary `gender`.** Rewriting this after launch means a data migration plus every filter in the matching engine. It costs nothing now.

```sql
CREATE TABLE user_vectors (
    user_id                     uuid PRIMARY KEY REFERENCES users(user_id),
    music_vector                vector(16),
    books_vector                vector(16),
    travel_vector               vector(16),
    cinema_vector               vector(16),
    own_chat_style_vector       vector(8),
    preferred_chat_style_vector vector(8),
    style_sample_count          integer NOT NULL DEFAULT 0,   -- confidence (F19)
    updated_at                  timestamptz NOT NULL
);
```

Every vector column is nullable. **NULL means "user skipped this section"** and drives the indicator variable `I_k` in §6.3. This is the only representation of missing data in the system — do not use zero vectors, which are indistinguishable from genuine data and produce meaningless cosine values.

`style_sample_count` exists because of F19: it lets the matching engine down-weight a `preferred_chat_style_vector` derived from two accepts rather than treating it as equally trustworthy as one derived from twenty.

**On dimensionality (F7):** 16 dimensions per taste category, 8 for chat style. These are *engineered trait vectors*, not LLM embeddings — derived from tag selections via a fixed projection, L2-normalised. §6.6 explains why this choice, and not 384-dimensional embeddings, is what makes the capacity model work. The `pgvector` type is used for storage convenience and for future ANN indexing; the matching engine reads these into memory and does its own math.

```sql
CREATE TABLE match_history (
    user_id        uuid NOT NULL,
    other_user_id  uuid NOT NULL,
    conversation_id uuid NOT NULL,
    outcome        text NOT NULL,          -- revealed | rejected | abandoned | expired
                                           --   | moderated | blocked | reported
    ended_at       timestamptz NOT NULL,
    resurface_after timestamptz NOT NULL,  -- drives repeat-match prevention (F17)
    PRIMARY KEY (user_id, other_user_id)
);

CREATE TABLE reports (
    report_id       uuid PRIMARY KEY,
    reporter_id     uuid NOT NULL,
    reported_id     uuid NOT NULL,
    conversation_id uuid NOT NULL,
    category        text NOT NULL,         -- harassment | sexual | scam | minor | other
    note            text,
    message_refs    uuid[],                -- specific messages cited
    created_at      timestamptz NOT NULL,
    status          text NOT NULL,         -- open | reviewing | actioned | dismissed
    reviewed_by     text,
    reviewed_at     timestamptz
);

CREATE TABLE blocks (
    user_id         uuid NOT NULL,
    blocked_user_id uuid NOT NULL,
    created_at      timestamptz NOT NULL,
    PRIMARY KEY (user_id, blocked_user_id)
);
```

`reports` and `blocks` close F15. Note that `blocks` is permanent and bidirectional in effect: the matching engine excludes a pair if a block exists in either direction.

### 5.2 Chat message store — Postgres now, Cassandra later

This is the schema that runs on PostgreSQL today and ports to Cassandra without redesign (P2, F12). The DDL below is PostgreSQL; the Cassandra equivalent follows each table where it differs.

#### conversations

```sql
CREATE TABLE conversations (
    conversation_id  uuid PRIMARY KEY,
    match_id         uuid NOT NULL,
    state            text NOT NULL,        -- blind | prompted | revealed | closed
    close_reason     text,                 -- rejected | abandoned | moderated | expired
    created_at       timestamptz NOT NULL,
    expires_at       timestamptz,
    first_bucket     text NOT NULL         -- 'YYYYMM' where history begins
);
```

Pure key lookup; ports unchanged. `first_bucket` bounds the backward walk through history buckets so pagination knows where to stop rather than guessing.

#### membership — stored twice, on purpose

```sql
CREATE TABLE conversation_members (
    conversation_id  uuid NOT NULL,
    user_id          uuid NOT NULL,
    participant_id   uuid NOT NULL,       -- the only identifier that reaches the wire (P1)
    alias            text NOT NULL,       -- 'Blue Fox'
    joined_at        timestamptz NOT NULL,
    PRIMARY KEY (conversation_id, user_id)
);

CREATE TABLE conversations_by_user (
    user_id          uuid NOT NULL,
    conversation_id  uuid NOT NULL,
    participant_id   uuid NOT NULL,
    alias            text NOT NULL,
    last_message_at  timestamptz,
    last_preview     text,
    PRIMARY KEY (user_id, conversation_id)
);
```

The same data keyed by each direction it is queried from. This is redundant in PostgreSQL and mandatory in Cassandra; writing both from day one means the migration changes no call sites.

#### messages

```sql
CREATE TABLE messages (
    conversation_id  uuid NOT NULL,
    bucket           text NOT NULL,        -- 'YYYYMM' of created_at
    created_at       timestamptz NOT NULL,
    message_id       uuid NOT NULL,
    sender_pid       uuid NOT NULL,        -- participant_id, not user_id (P1)
    client_msg_id    uuid NOT NULL,
    content_type     text NOT NULL,        -- text | image | system
    body             text,
    deleted          boolean NOT NULL DEFAULT false,
    PRIMARY KEY (conversation_id, bucket, created_at, message_id)
) PARTITION BY LIST (bucket);

CREATE INDEX messages_page_idx
    ON messages (conversation_id, bucket, created_at DESC, message_id DESC);
```

Cassandra equivalent (F12):

```cql
CREATE TABLE messages_by_conversation (
    conversation_id  uuid,
    bucket           text,
    created_at       timestamp,
    message_id       uuid,
    sender_pid       uuid,
    client_msg_id    uuid,
    content_type     text,
    body             text,
    deleted          boolean,
    PRIMARY KEY ((conversation_id, bucket), created_at, message_id)
) WITH CLUSTERING ORDER BY (created_at DESC, message_id DESC)
  AND compaction = {
      'class': 'TimeWindowCompactionStrategy',
      'compaction_window_unit': 'DAYS',
      'compaction_window_size': 7
  }
  AND default_time_to_live = 7776000;   -- 90 days: the outer bound (§10.1)
```

**On the flat TTL.** A table-level TTL cannot express §10.1's two retention classes, because a conversation's outcome is not known when its early messages are written and Cassandra cannot extend a row's TTL without rewriting it. The 90-day TTL is therefore the *outer bound* for every message; conversations that close without reveal are deleted earlier by a scheduled partition-delete job reading `conversations` for rows in state `closed` older than 30 days. TTL is the backstop that guarantees nothing outlives 90 days even if the job fails; the job is what implements the shorter class.

The only structural difference is the double-paren partition key. Three things to understand:

- **The bucket is what fixes F12.** Partitioning by `conversation_id` alone means a long conversation grows without bound, degrading reads and making repair expensive. Monthly buckets keep partitions well under the ~100 MB target. For this product most conversations never outlive one bucket, so multi-bucket reads are a cold path rather than the norm.
- **TWCS is not optional.** Append-only time-series data under the default `SizeTieredCompactionStrategy` compacts the same rows repeatedly forever. TWCS groups SSTables by time window so expiry drops whole files.
- **`default_time_to_live` gives retention for free**, which §10 depends on. The PostgreSQL equivalent is dropping monthly list partitions on a schedule.

#### idempotency and read state

```sql
CREATE TABLE message_dedup (
    conversation_id  uuid NOT NULL,
    client_msg_id    uuid NOT NULL,
    message_id       uuid NOT NULL,
    created_at       timestamptz NOT NULL,
    PRIMARY KEY (conversation_id, client_msg_id)
);

CREATE TABLE read_state (
    user_id            uuid NOT NULL,
    conversation_id    uuid NOT NULL,
    last_read_at       timestamptz NOT NULL,
    last_read_message  uuid,
    PRIMARY KEY (user_id, conversation_id)
);
```

`message_dedup` is checked before every append. It is what makes a mobile client's post-reconnect retry safe without lightweight transactions — a mechanism you specifically want to avoid in Cassandra. Give it a 24-hour TTL; retries do not arrive a week later.

`read_state` is pointer-based rather than counter-based. Unread count is derived from messages newer than the pointer. No counter tables, no `COUNT(*)`, nothing that breaks on either engine.

#### The inbox query

"My conversations, newest first" is the query with no natural Cassandra shape, because ordering by a mutable column requires it to be a clustering key, and clustering keys are immutable.

For this product it dissolves: a user has tens of conversations, not thousands. Read the whole `conversations_by_user` partition — one partition read, bounded size — and **sort by `last_message_at` in application memory**. Identical code on both engines, no tombstones, no ordering constraint.

> This works only because the partition is naturally small. It stops being true if group chats or communities are ever added. Leave a comment in the repository saying so.

#### Store interface (P2)

```go
package domain

type MessageStore interface {
    Append(ctx context.Context, convID ConversationID, m Message) (Message, error)
    Page(ctx context.Context, convID ConversationID, before Cursor, limit int) ([]Message, Cursor, error)
    Since(ctx context.Context, convID ConversationID, after Cursor) ([]Message, error)
    FindByClientID(ctx context.Context, convID ConversationID, clientID uuid.UUID) (Message, bool, error)
}
```

Note what is absent: no `Query`, no filter predicates, no sort options. A caller physically cannot request something Cassandra could not serve. If a future feature needs full-text search over messages, that is a different interface backed by a different store — not an extra method here.

### 5.3 Redis — ephemeral matchmaking state

All keys carry TTLs. Nothing here survives a flush, and nothing here needs to (P4).

| Key | Type | TTL | Contents |
|:--|:--|:--|:--|
| `q:h3:{res}:{hex}` | ZSET | 15 min | member = `user_id`, score = `enqueued_at` unix seconds |
| `q:payload:{user_id}` | STRING (JSON) | 15 min | candidate payload — vectors, filters, origin hex |
| `claim:{user_id}` | STRING | 30 s | claim sentinel for the atomic pop protocol (§6.5) |
| `seen:{user_id}` | ZSET | — | member = `other_user_id`, score = `resurface_after` (§6.7) |
| `cooldown:{user_id}` | STRING | until expiry | mirror of `users.cooldown_until` for gateway reads |
| `presence:{user_id}` | STRING | 45 s | pod id holding the socket; refreshed on pong |
| `typing:{conv}:{pid}` | STRING | 5 s | typing indicator |
| `ticket:{ticket_id}` | STRING | 30 s | single-use WebSocket handshake ticket (§7.4) |

**F4 — the payload is no longer the ZSET member.** In v1 the member was the JSON blob. ZSET members are unique and matched byte-for-byte, so removing a user required reconstructing their exact original JSON, and any vector update produced a duplicate queue entry for the same person. The member is now `user_id`; the payload lives in a companion key. `ZREM`, dedup and updates all become trivial.

**Location retention.** ZSET members cannot carry individual TTLs, so the key TTL alone would let a stale `user_id` outlive the 15-minute location window of §10.1. Every read therefore trims first:

```
ZREMRANGEBYSCORE q:h3:{res}:{hex} -inf {now - 900}
```

The key TTL is a backstop for cells that stop being read at all. Together these guarantee no user's cell membership is inferable more than 15 minutes after they enqueued.

**Redis Cluster note.** The claim protocol in §6.5 touches keys for two different users in one script, and under Redis Cluster all keys in a script must hash to the same slot. Matched pairs are routinely in *different* H3 cells — that is the whole point of `gridDisk` (§6.1) — so tagging claim keys by cell would produce `CROSSSLOT` errors on exactly the normal case, and tagging by the scanning worker's cell would let a boundary user be claimed twice under two different tags, reopening F3.

The correct approach is a **single constant hash tag shared by every claim key**: `claim:{match}:{user_id}`. All claims land in one slot, so the script is always single-slot and the sentinel stays globally unique per user. The cost is that claim traffic is not sharded, which is irrelevant at any plausible scale — claims are two small writes per match. Simply running matchmaking against a non-clustered Redis instance is equally valid and is the launch choice.

### 5.4 Event bus

Launch uses **Redis Streams** with consumer groups; the target topology uses **Kafka**. Both sit behind one Go interface:

```go
type EventBus interface {
    Publish(ctx context.Context, topic string, key string, payload []byte) error
    Subscribe(ctx context.Context, topic, group string, h Handler) error
}
```

Redis Streams gives ordering per stream, consumer groups, acknowledgement and replay — everything the launch event volume needs, using infrastructure already deployed. Kafka becomes worth its operational cost at sustained six-figure events per minute or when a consumer needs long-horizon replay.

Topics and retention are listed in §4.4 and §10.2.

---

## 6. Matching engine

### 6.1 Spatial strategy

#### Resolution choice (F5)

v1 started at H3 resolution 8. Average cell area at each resolution:

| Resolution | Avg. area | Rough equivalent |
|:--|:--|:--|
| 5 | 252.9 km² | Metro region |
| 6 | 36.1 km² | City district |
| 7 | 5.16 km² | Neighbourhood cluster |
| 8 | 0.737 km² | A few city blocks |

The v1 capacity model assumed 5,000 concurrent users in a resolution-8 cell. Even at Mumbai densities a 0.74 km² cell holds roughly 20,000 residents, of whom the concurrently-active daters at any instant number in the **tens**. The system was designed for the opposite of the problem it will actually have.

Consequence: nearly every user would find an empty cell, wait out the roll-up window, and repeat. Climbing res 8 → 7 → 6 at 30 seconds a step is 90 seconds of spinner before the first candidate appears — on the single screen where a new user decides whether the product works.

**Decision: start at resolution 6.** Roll up to 5 for sparse regions. Subdivide to 7 only in cells where measured concurrent density sustains it — a runtime configuration keyed by hex, not a global constant.

#### Neighbour search (F6)

Parent roll-up handles sparsity. It does not handle boundaries: two users 100 m apart on opposite sides of a cell edge are in different queues and will never meet, no matter how compatible.

The fix is `gridDisk` (kRing) — search the user's own cell plus its six neighbours at the same resolution:

```go
cells := h3.GridDisk(originCell, 1)   // 7 cells: self + ring 1
```

Both mechanisms are required and they solve different problems. kRing widens the search at constant resolution; roll-up coarsens resolution when even the widened search is empty.

#### Roll-up ladder

| Stage | Elapsed | Search set | Launch θ |
|:--|:--|:--|:--|
| 0 | 0–20 s | res 6, `gridDisk(origin, 1)` | 0.60 |
| 1 | 20–50 s | res 6, `gridDisk(origin, 2)` | 0.56 |
| 2 | 50–90 s | res 5, `gridDisk(parent, 1)` | 0.52 |
| 3 | 90 s+ | res 5, `gridDisk(parent, 2)` | 0.46 (floor) |

Thresholds are starting values tuned to the score range actually achievable at launch, when no user has chat-style history — see the calibration note in §6.3. They rise as the population matures. The floor exists so the system never proposes a match it cannot defend; a user who reaches stage 3 with no candidate is told honestly that the area is quiet and offered a notification when it is not. Silently matching someone at θ = 0.2 to fill the screen is worse than an empty state.

### 6.2 Candidate payload

```json
{
  "user_id": "0f8b...",
  "enqueued_at": 1755950400,
  "origin_cell": "862830827ffffff",
  "stage": 0,
  "filters": {
    "gender": "woman",
    "seeking": ["man", "nonbinary"],
    "age": 27,
    "age_range": [24, 33]
  },
  "coverage": ["music", "travel", "cinema"],
  "vectors": {
    "music":  [0.11, 0.42, ...],
    "travel": [0.51, 0.93, ...],
    "cinema": [0.30, 0.14, ...],
    "own_style":  [0.22, 0.61, ...],
    "pref_style": [0.19, 0.55, ...]
  },
  "style_samples": 4
}
```

`coverage` lists the categories with data — the wire form of the `I_k` indicator. `books` is absent here, so `I_books = 0` for every comparison involving this user. Missing categories are omitted entirely rather than sent as zero vectors, which would be indistinguishable from real data.

### 6.3 Scoring (F1, F2)

#### Hard filters first

Before any vector math, reject the pair if any holds. All are cheap boolean checks and they eliminate the majority of candidates:

- gender/seeking incompatible in either direction
- age outside either user's stated range
- either user banned or in cooldown
- a `blocks` row exists in either direction
- the pair is in either user's `seen` set with `resurface_after` in the future (§6.7)
- either user is already claimed (§6.5)

#### The v1 formula and why it failed

v1 computed:

$$\text{Score}(A,B) = \frac{\sum_{k \in K} I_k \, w_k \, \cos(\mathbf{V}_k^A, \mathbf{V}_k^B)}{\sum_{k \in K} I_k \, w_k}$$

The intent — not penalising users who skip a section — was right. The effect was the opposite of the intent.

Normalising by the shared weight makes the score a *conditional average over shared categories only*. A pair who both filled in only Music and happen to align scores 0.95. A pair who filled in all five and average 0.80 scores 0.80. **The sparse profile wins.** The formula does not merely avoid penalising incompleteness; it actively rewards it, and it does so most strongly for the users about whom the system knows least.

It also divides by zero when two users share no categories at all (F2). In Go the result is `NaN`, which compares false against every threshold and sorts unpredictably — a silent corruption rather than an error.

#### Revised formula

Let $K$ be the taste categories, $w_k$ the baseline weights with $\sum_k w_k = 1$, and $I_k = 1$ when **both** users have data for $k$.

Define coverage:

$$C(A,B) = \sum_{k \in K} I_k \, w_k \qquad C \in [0, 1]$$

**Guard (F2):** if $C < C_{\min}$ (default 0.25) the pair is rejected outright. Two users with almost nothing in common to compare are not a match at any similarity; they are an absence of evidence. This eliminates the division-by-zero case structurally rather than special-casing it.

Otherwise the conditional similarity is:

$$S(A,B) = \frac{1}{C(A,B)} \sum_{k \in K} I_k \, w_k \, \cos(\mathbf{V}_k^A, \mathbf{V}_k^B)$$

and the final score applies a coverage discount:

$$\boxed{\ \text{Score}(A,B) = S(A,B) \cdot C(A,B)^{\gamma}\ } \qquad \gamma = 0.4$$

$\gamma$ controls how hard incompleteness is discounted. At $\gamma = 0$ the formula degenerates to v1. At $\gamma = 1$ it becomes a plain weighted sum, which over-penalises — a user who genuinely has no opinion on books should not be capped at 0.8. $\gamma \approx 0.4$ sits between: high coverage wins at equal similarity, but a partially-filled profile remains competitive.

Worked comparison, using the weights in the table below and $\gamma = 0.4$:

| Pair | Shared categories | $S$ | $C$ | $C^{\gamma}$ | Score |
|:--|:--|--:|--:|--:|--:|
| New users, music only | music | 0.95 | 0.22 | — | **rejected** ($C < C_{\min}$) |
| New users, music + cinema | music, cinema | 0.95 | 0.35 | 0.657 | **0.624** |
| New users, all four tastes | music, books, travel, cinema | 0.80 | 0.66 | 0.847 | **0.677** |
| Established users, everything | all four + chat style | 0.80 | 1.00 | 1.000 | **0.800** |

The ordering is now the intuitive one: the pair with a near-perfect match on two categories loses to the pair with a merely good match across four, and the incentive gradient points toward completing your profile rather than away from it.

**Threshold calibration follows from this.** Because chat style carries 0.34 of the baseline weight and is unavailable to new users (§6.3, confidence weighting), maximum achievable coverage at launch is 0.66, capping any new pair's score at $0.66^{0.4} = 0.847$. A threshold tuned for a mature population would reject everyone on day one. The ladder in §6.1 therefore uses launch-calibrated values; raise them as the population's style coverage matures, guided by the score-versus-outcome distribution in §12.2.

**Alternative worth benchmarking:** shrinkage toward a neutral prior — treat each missing category as similarity $\mu = 0.5$ with pseudo-weight $m \approx 0.3$:

$$S'(A,B) = \frac{\sum_k I_k w_k \cos_k + m\mu}{C + m}$$

This is better behaved statistically and has no free exponent, but is harder to explain to a product team reading a dashboard. Ship the coverage discount; A/B the shrinkage version once there is accept-rate data to judge by.

#### Chat style is dual-sided

Chat style is not symmetric — it asks whether A's style suits what B likes, and separately whether B's style suits what A likes:

$$\text{Style}(A,B) = \tfrac{1}{2}\cos(\mathbf{own}^A, \mathbf{pref}^B) + \tfrac{1}{2}\cos(\mathbf{own}^B, \mathbf{pref}^A)$$

with $I_{\text{style}} = 1$ only when all four vectors exist.

**Confidence weighting (F19).** `preferred_chat_style_vector` is a rolling average over partners a user has accepted. With a reveal gate at a dozen messages per side and a cooldown on rejection, a user accumulates a handful of accepts over months. A rolling average over $n = 2$ is noise dressed as signal.

The style weight is therefore scaled by sample count:

$$w_{\text{style}}^{\text{eff}} = w_{\text{style}} \cdot \min\left(1, \frac{n_A}{n_{\text{full}}}\right) \cdot \min\left(1, \frac{n_B}{n_{\text{full}}}\right), \qquad n_{\text{full}} = 8$$

A brand-new user contributes zero style weight; the remaining categories renormalise automatically through $C$. Build the plumbing now, let the weight grow with evidence.

#### Baseline weights

| Category | $w_k$ |
|:--|--:|
| Music | 0.22 |
| Books | 0.13 |
| Travel | 0.18 |
| Cinema | 0.13 |
| Chat style | 0.34 |

All values are runtime configuration, not constants. Chat style carries the largest baseline weight because it is the only dimension derived from observed behaviour rather than self-report — but its effective weight is near zero for new users, so at launch the taste vectors carry essentially all of the signal. Expect to retune these against reveal rate within weeks of real traffic.

### 6.4 Matching loop: incremental, not batch

v1 framed matching as an $O(N^2)$ sweep over each cell. That is the right model for a periodic batch, but it is the wrong model for the actual workload — and it is dramatically more expensive than necessary.

The system does not need the globally optimal pairing of everyone waiting. It needs each waiting user matched to *someone good enough*, fast. That is an arrival-driven problem:

**On arrival.** A new candidate is compared against the users currently queued in its search set. That is $O(N)$ per arrival with $N$ = current queue depth, not $O(N^2)$ per sweep. Best scoring candidate above θ wins; if none clears θ, the arrival joins the queue.

**Periodic sweep.** Every 10 seconds a worker re-evaluates each cell's queue for users whose stage has advanced (θ lowered, search set widened). This is bounded by queue depth, not by total arrivals.

Consequences:

- Cost is linear in arrival rate, so the engine scales with traffic rather than with the square of it.
- Latency is a single comparison pass — typically single-digit milliseconds — rather than a wait for the next sweep.
- Queue depth stays low precisely because matching is eager, which keeps each pass cheap. The pathological case the $O(N^2)$ model worried about is self-limiting.

The batch sweep remains as a straggler-cleanup mechanism, not as the primary path.

### 6.5 Atomic claim protocol (F3)

v1 had no mechanism preventing two workers from claiming the same user. Workers polling overlapping `gridDisk` sets — which now overlap by design — will race, and the failure mode is a user placed in two conversations simultaneously.

Claiming is done with a Lua script, which Redis executes atomically:

```lua
-- KEYS[1] = queue zset for the cell
-- ARGV[1] = user A, ARGV[2] = user B, ARGV[3] = claim TTL seconds
local ka = 'claim:' .. ARGV[1]
local kb = 'claim:' .. ARGV[2]

if redis.call('SET', ka, '1', 'NX', 'EX', ARGV[3]) == false then
  return 0                                    -- A already claimed
end
if redis.call('SET', kb, '1', 'NX', 'EX', ARGV[3]) == false then
  redis.call('DEL', ka)                       -- release A, do not deadlock
  return 0
end

redis.call('ZREM', KEYS[1], ARGV[1], ARGV[2])
redis.call('DEL', 'q:payload:' .. ARGV[1], 'q:payload:' .. ARGV[2])
return 1
```

Rules around it:

- The claim TTL (30 s) exceeds the time to create a conversation and emit `match.created`, so a worker that crashes mid-flow releases both users automatically rather than stranding them.
- On successful conversation creation the claim keys are deleted explicitly.
- On failure the worker re-enqueues both users with their **original** `enqueued_at` score, so a failed match does not send them to the back of the queue.
- Claim acquisition is always ordered by lexicographic `user_id` to avoid the classic two-worker deadlock where each holds one of the pair.

### 6.6 Capacity model (F7)

v1 claimed 5,000 users per cell, ~12.5M comparisons, ~1 second. The claim is only reachable at very low vector dimensionality, which contradicts §3A of v1 describing pgvector-stored LLM embeddings.

Cost per pair is approximately $C \times d$ fused multiply-adds, for $C$ categories of $d$ dimensions:

Taking $C = 5$ and $d = 16$ as a round figure for this system (four taste categories at 16 dimensions plus a dual-sided style comparison over 8-dimensional vectors, which nets to roughly the same work):

| Vector source | $d$ | Per-pair FMA | 1M pairs, 1 core |
|:--|--:|--:|--:|
| Engineered trait vectors (this spec) | 16 | ~80 | ~60 ms |
| Small sentence embeddings | 384 | ~1,920 | ~1.4 s |
| Large embeddings | 1,536 | ~7,680 | ~5.5 s |

This is why §5.1 specifies 16-dimensional engineered vectors rather than raw embeddings. Combined with incremental matching (§6.4), the realistic per-arrival cost — a few hundred comparisons against a queue depth in the tens — is microseconds. Vector math is not the bottleneck in this system; Redis round-trips are.

If subjective embeddings from the AI Profile Builder are introduced later, brute-force comparison stops being viable and the engine must move to approximate nearest neighbour (pgvector HNSW, or an in-process index such as `usearch`) over a pre-filtered candidate set. That is a different engine, and it should be a deliberate decision with its own design, not an accident of raising a dimension constant.

### 6.7 Repeat-match prevention (F17)

Nothing in v1 stopped the same pair being rematched the moment a cooldown expired — a strongly negative experience, particularly for the user who was rejected.

Every concluded match writes to both the durable `match_history` table and the Redis `seen:{user_id}` ZSET (score = `resurface_after` unix timestamp). The hard-filter stage checks the ZSET; Redis is a cache of the table and is rebuilt from it on miss.

| Outcome | `resurface_after` |
|:--|:--|
| Revealed (either party later unmatches) | never — permanent exclusion |
| Rejected by either party | +365 days |
| Abandoned (one party stopped replying) | +90 days |
| Expired before threshold | +30 days |
| Blocked or reported by either party | never |
| Closed by moderation | never |

Expired entries are trimmed with `ZREMRANGEBYSCORE seen:{user} -inf {now}` on each read, which keeps the set bounded without a sweeper job.

---

## 7. Real-time chat engine

### 7.1 Layered design

Four layers, each independently replaceable. The dependency direction is one-way and enforced by lint, not by discipline alone.

```
transport/ws  ──┐
hub           ──┼──▶  domain  ◀──  store/{postgres,cassandra,memory}
presence      ──┘        │
                         └── depends on nothing but the standard library
```

**`domain`** owns the types and the interfaces it needs (`ports.go`), plus the service methods: `SendMessage`, `JoinConversation`, `MarkRead`, `Sync`, `RequestReveal`, `RespondReveal`. It imports no sibling package. The test for whether the layering is real: `SendMessage` must be callable from an HTTP handler, a test, or a CLI with no WebSocket involved.

**`transport/ws`** handles the upgrade, authentication, and the two per-connection goroutines. It knows how to move bytes and nothing about what a message means.

**`hub`** holds the connection registry and the `Broadcaster` implementation.

**`store`** implements the domain's persistence interfaces. Three implementations: `postgres` (launch), `cassandra` (empty until §5.2's migration), `memory` (tests).

Enforce the direction with `depguard` in `golangci-lint`, forbidding `internal/chat/domain` from importing anything under `store/` or `transport/`. It is a few lines of configuration and it catches the drift that otherwise accumulates silently.

`store/memory` is not optional. An in-memory implementation lets domain tests run in milliseconds with no database, and it is an independent proof that the interface has not leaked SQL semantics. If it is awkward to write, the ports are wrong — useful feedback long before Cassandra day.

### 7.2 Hub concurrency model

Per connection, exactly two goroutines:

- **`readPump`** — loops on `ReadMessage`, decodes the envelope, dispatches to the domain service.
- **`writePump`** — loops on a buffered `send chan []byte`, writes frames, and sends pings on a ticker.

**The invariant:** only `writePump` ever writes to the socket. `gorilla/websocket` permits one concurrent reader and one concurrent writer and no more. Everything else that wants to reach this client pushes onto `send`.

```go
type Hub struct {
    mu    sync.RWMutex
    convs map[ConversationID]map[*Client]struct{}
    users map[UserID][]*Client
}

func (h *Hub) Broadcast(cid ConversationID, frame []byte) {
    h.mu.RLock()
    targets := make([]*Client, 0, len(h.convs[cid]))
    for c := range h.convs[cid] {
        targets = append(targets, c)
    }
    h.mu.RUnlock()              // release BEFORE any I/O

    for _, c := range targets {
        select {
        case c.send <- frame:
        default:
            c.CloseSlow()        // slow client is dropped, never blocks the hub
        }
    }
}
```

Three rules that matter:

1. **Copy the target set under `RLock`, then release before sending.** Holding a read lock across I/O blocks every join and disconnect for the duration and is the most common way an `RWMutex` makes a system slower rather than faster.
2. **A full `send` buffer closes the client.** Back-pressure must not propagate into the hub. A client on a bad connection is dropped and recovers through §7.5's sync — which is precisely why sync exists.
3. **Never call an `RLock`-taking method from inside another one.** Go queues a pending writer ahead of new readers to prevent writer starvation, so recursive `RLock` deadlocks. There is also no lock upgrade: `RUnlock` then `Lock` then re-check.

Heartbeats: `SetReadDeadline` extended by the pong handler, ping every 25 s, read deadline 60 s. Without this, dead mobile connections linger in the registry and broadcasts are delivered to nobody.

### 7.3 Wire protocol

Every frame is a tagged envelope, which is what allows new features without a protocol version bump:

```json
{
  "v": 1,
  "type": "message.send",
  "id": "client-generated-uuid",
  "cid": "conversation-uuid",
  "ts": 1755950400123,
  "payload": { }
}
```

| Direction | Type | Payload | Notes |
|:--|:--|:--|:--|
| C→S | `message.send` | `body`, `content_type` | `id` is the idempotency key |
| C→S | `sync` | `since` cursor | Replay after reconnect (§7.5) |
| C→S | `typing.start` / `typing.stop` | — | Rate-limited, never persisted |
| C→S | `read.mark` | `message_id` | Advances `read_state` |
| C→S | `reveal.respond` | `accept: bool` | Only valid in `prompted` state |
| C→S | `report.submit` | `category`, `note`, `message_refs` | §8.2 |
| S→C | `message.new` | full message, `sender_pid` | Never contains `user_id` (P1) |
| S→C | `message.ack` | `client_id`, `message_id`, `ts` | Flips the client's sending state |
| S→C | `sync.result` | `messages[]`, `next` cursor | Paged |
| S→C | `typing` | `participant_id` | |
| S→C | `read.receipt` | `participant_id`, `message_id` | |
| S→C | `reveal.prompt` | `deadline` | |
| S→C | `reveal.result` | `outcome`, `profile?` | Profile present only on mutual accept |
| S→C | `conversation.closed` | `reason` | Deliberately coarse (§7.7) |
| S→C | `error` | `code`, `message`, `retriable` | |

This table is the contract for both the web and mobile clients and belongs in `api/ws-protocol.md`, versioned alongside the code. If it lives only in Go structs, two client teams will reverse-engineer it from packet captures and get it subtly different.

### 7.4 Authentication across web and mobile

The two clients diverge here and it catches people out.

Mobile clients can set an `Authorization: Bearer` header on the WebSocket handshake. **Browsers cannot** — the browser WebSocket API exposes no header option. Both must be supported.

The ticket flow, used by both for uniformity:

1. Client calls `POST /ws/ticket` over normal HTTPS with its JWT.
2. Gateway verifies the JWT, checks ban and cooldown status, and issues an opaque single-use ticket stored at `ticket:{id}` in Redis with a 30-second TTL.
3. Client connects to `wss://…/ws?ticket=<id>`.
4. Chat engine `GETDEL`s the key. Present → authenticated. Absent → reject before allocating anything.

Also required at upgrade time:

- **Verify the `Origin` header.** WebSockets are not protected by the same-origin policy or CORS; skipping this is a genuine cross-site hijacking vector.
- **Authorise per conversation, not just per connection.** A valid token for user A must not permit joining a conversation A is not a member of. Check `conversation_members` on every subscribe.

### 7.5 Reconnect and sync (F16)

v1 specified no recovery path. Mobile clients disconnect constantly — backgrounding, network handover, tunnel timeouts — and without sync those messages are simply lost, silently.

The client tracks the last `message_id` it has rendered per conversation. On reconnect it sends `{"type":"sync","cid":…,"payload":{"since":<cursor>}}` and the server replays from the store, paged.

This single mechanism is what makes at-most-once socket delivery acceptable: **the socket is a fast path, the store is the source of truth** (P3). Designed in from the start, a lost frame is a non-event.

Client-side reconnect uses exponential backoff with jitter. Without jitter, a deploy causes every client to reconnect simultaneously and the new pods fall over.

### 7.6 Delivery semantics

- **Idempotency.** Every `message.send` carries a client-generated UUID. The server checks `message_dedup` before appending. A retry after an ambiguous disconnect produces the same message, not a duplicate.
- **Ordering.** The server assigns `created_at` at write time. Client timestamps are recorded for diagnostics but never used for ordering — device clocks are wrong often enough to matter.
- **Acknowledgement.** `message.ack` returns the server id and timestamp so the client can replace its optimistic local entry.
- **Failure.** If persistence fails, no ack is sent and no broadcast occurs. The client's retry (same `client_msg_id`) is the recovery path. Never broadcast a message that is not durable — the alternative is one user seeing a message the other never receives and neither can find later.

### 7.7 Reveal state machine (F18)

```
  BLIND ──gate met──▶ PROMPTED ──both accept──▶ REVEALED
    │                    │
    │                    └──either declines / timeout──▶ CLOSED
    └──abandon / moderation / expiry──▶ CLOSED
```

**Gate conditions.** v1 used "25 total messages", which is satisfied by one user sending "hi" twenty-five times. All of the following must hold:

| Condition | Default |
|:--|:--|
| Messages sent by *each* participant | ≥ 12 |
| Elapsed since conversation opened | ≥ 5 min |
| Median message length, each participant | ≥ 15 chars |
| No open moderation flag on the conversation | required |

Values are configuration. The principle is that the gate must measure *mutual, substantive* engagement, and every individual criterion is gameable in isolation.

**Prompt.** The server broadcasts `reveal.prompt` with a deadline (default 5 min). Each client responds `reveal.respond`.

**On mutual accept.** State → `revealed`. Profiles and photos are resolved server-side and delivered over the socket. `match.revealed` is emitted; Identity Core folds each partner's `own_chat_style_vector` into the other's `preferred_chat_style_vector` and increments `style_sample_count`.

**On decline or timeout.** State → `closed`. Both clients receive `conversation.closed` with a **deliberately coarse reason**: neither user is told who declined, or that a decline happened at all rather than a timeout. This is a safety decision, not a UX nicety — disclosing the rejecter is a direct route to retaliatory harassment, and the anonymity that makes retaliation hard is the product's core asset.

**Response asymmetry.** The first responder's answer is not revealed to the second before they answer. Both responses are collected, then the outcome is computed. Otherwise the second user is answering a different question.

---

## 8. Moderation and safety

### 8.1 Three-layer pipeline (F10, F11)

In v1 every moderation layer was asynchronous, downstream of Kafka. Two problems follow. First, the harmful message has already been delivered to the person it targets — the system records harm rather than preventing it. Second, an NLP toxicity classifier bans users directly with no human in the loop.

The revised pipeline splits by latency requirement and by confidence (P6).

#### Layer 0 — inline, synchronous, in the Go chat engine

Runs before the message is persisted or broadcast. Budget: under 1 ms.

- **Aho–Corasick dictionary match** over a normalised form of the text (case-folded, leetspeak-decoded, zero-width and combining characters stripped). Curated per severity class.
- **Regex detection of contact exfiltration** — phone numbers, email addresses, social handles, payment identifiers. This is doubly important for a blind product: moving off-platform before reveal defeats both the concept and every safety mechanism in it.

Action on a severe-class hit: the message is **not delivered and not persisted**. The sender receives an `error` frame. The event is recorded for the safety record. Contact-exfiltration hits before reveal are soft-blocked with an explanatory message rather than treated as abuse.

#### Layer 1 — asynchronous, Python Safety Worker

Everything that passes Layer 0 is published to `moderation.candidate`. The worker runs a multilingual toxicity and harassment classifier and emits `moderation.verdict`.

| Score | Action |
|:--|:--|
| ≥ high threshold | Quarantine the conversation immediately, enqueue for human review at top priority |
| mid band | Flag and accumulate against the user's rolling score; no user-visible action |
| below | Clear |

**Language reality.** A significant fraction of messages will be Hinglish or otherwise code-mixed and romanised. Most off-the-shelf English toxicity models score this poorly in both directions — missing genuine abuse and flagging ordinary conversation. Requirements: use a multilingual model (XLM-R family or equivalent), evaluate explicitly on a romanised-Hindi test set before it gates anything, and maintain the Layer 0 dictionary in transliterated forms. Track false-positive rate as a first-class metric with an alert threshold, not as an afterthought.

#### Layer 2 — human review

The review queue is the only path to a permanent ban, with two exceptions handled automatically: content matching the child-safety class, and credible threats of violence. Both are immediate suspensions with mandatory post-hoc human review.

Otherwise:

- **First confirmed report** → warning delivered in-app.
- **Second** → temporary suspension (7 days).
- **Third** → permanent ban.

Every ban is appealable and every appeal reaches a human. Wrongly banning a genuine user is a worse outcome than a delayed ban, and an automated system with no appeal path will produce wrongful bans continuously and invisibly.

### 8.2 User-initiated report and block (F15)

Absent from v1 entirely. AI moderation supplements user reporting; it never replaces it. This is table stakes for a dating product and its absence is the first thing an app-store safety review flags.

**Report** is available from every conversation at every state, requiring at most two taps. `report.submit` carries a category, an optional note, and optional `message_refs`. Effects, immediately and without waiting for review:

1. The conversation closes for the reporter.
2. The pair is permanently added to both seen-sets (§6.7).
3. A `reports` row is created and enters the human queue.
4. The last 50 messages are snapshotted into evidence storage with an independent retention clock (§10.1), so a later deletion or TTL expiry cannot destroy the evidence.

**Block** is separate and lighter: no report, no review, permanent mutual exclusion from matching. It exists so that a user who simply does not want to see someone again is not forced to accuse them of anything.

**Reports are never disclosed to the reported user.** No notification, no behaviour change they could detect. Retaliation risk is the entire reason.

### 8.3 Ban enforcement

`user.banned` is emitted by Identity Core. The chat engine subscribes, force-terminates every socket for that user, and closes their active conversations with a neutral reason to the counterparty. The gateway rejects new tickets, so reconnection is impossible even with a valid unexpired JWT.

### 8.4 Age verification (F14)

Absent from v1, and the highest-severity gap in the document. Anonymous stranger-matching with no age gate is not a feature omission; it is a safeguarding failure and a regulatory one.

Minimum requirements before launch:

1. **Date of birth at registration**, stored as a date (§5.1). Users under 18 are refused, and the refusal is recorded against the device and phone hash to prevent a trivial retry with a different date.
2. **Verification tied to the identity check.** The liveness/document check that establishes `identity_verified_at` also establishes `age_verified_at`. Until both are set, the account is restricted — matching is permitted, but reveal is not.
3. **Under-18 reports are a distinct, top-priority category** in the reporting flow, with immediate suspension pending review rather than queued handling.
4. **Never render a verification badge from an unverified flag** (§8.5).

### 8.5 Anti-catfish and the verification stub (F13)

v1 described a stub setting `is_verified = true`. A stub that marks everyone verified is worse than having no column, because product code, ranking and UI will all learn to trust it, and the day a real check is introduced the field silently changes meaning.

The revision: nullable timestamps defaulting to NULL, plus `verification_method` recording *how* verification happened. The UI renders a badge only when the timestamp is non-null and the method is in the trusted set. A stub can populate `verification_method = 'stub'`, which is never in the trusted set — so development is unblocked while the badge stays honest.

The real check at launch is a liveness selfie compared against the revealed profile photo, run at reveal time rather than registration, which keeps friction off the signup funnel while placing the check exactly where identity starts to matter.

---

## 9. Cooldown and rejection policy (F8, F9)

### 9.1 The contradiction in v1

The v1 summary said the cooldown was "enforced by the client"; the topology said the gateway blocks requests during cooldown. Only the second is real. Client-side enforcement is bypassed by anyone with a proxy and an afternoon, and this cooldown is the primary defence against serial rejection abuse.

**Enforcement is server-side, at the gateway**, checked on every matchmaking request against `cooldown:{user_id}` in Redis with `users.cooldown_until` as the durable record. The client also reads the timestamp, but only to render a countdown — never as the control.

### 9.2 The policy itself

v1 applied a 24-hour cooldown to **both** users on any rejection. If A declines B, B is banned from the product for a day for having done nothing. This is a serious retention problem and, more importantly, it is unjust in a way users will correctly perceive: the person who was rejected is punished for being rejected.

Revised:

| Party | Consequence |
|:--|:--|
| The user who declined | 2-hour matchmaking cooldown, plus a daily decline budget (default 8) |
| The user who was declined | No cooldown. A 10-minute re-queue delay only, to avoid an instant rebound match |
| Both | Pair added to seen-sets for 365 days (§6.7) |
| Mutual decline | 2 hours for both |

The decline budget replaces the blunt 24-hour penalty as the anti-abuse mechanism. Someone cycling through matches to farm reveals hits the budget; someone who declined one poor match is not locked out of the product for a day.

Neither user is told which of them declined (§7.7).

---

## 10. Privacy, retention and compliance (F20)

The system holds intimate conversation content, precise location and identity documents for a user base in India, which brings it under the **Digital Personal Data Protection Act 2023**. This section is not optional and it is far cheaper to design in than to retrofit.

### 10.1 Retention schedule

| Data | Retention | Mechanism |
|:--|:--|:--|
| Messages, revealed conversation | 90 days after last activity | Cassandra TTL / PG partition drop |
| Messages, closed without reveal | 30 days | Scheduled partition-delete job; TTL is only the 90-day backstop (§5.2) |
| Message evidence snapshots (reports) | 1 year, independent clock | Separate store, not TTL'd with messages |
| Chat telemetry (aggregates, no text) | 2 years | — |
| `moderation.candidate` topic | 24 hours | Topic retention |
| All other event topics | 7 days | Topic retention |
| Location (H3 index) | 15 minutes | Redis TTL — never persisted |
| Identity verification artifacts | 90 days post-verification, then hash only | Scheduled purge |
| Account after deletion request | 30-day grace, then erasure | §10.3 |

### 10.2 Message text in the event bus

v1 routed every raw message through Kafka on `chat-moderation-stream` with no retention statement, creating a second full copy of the most sensitive data in the system with different access controls and different lifetime from the primary store.

Revised: `moderation.candidate` is the only topic carrying message text; its retention is 24 hours; it is excluded from archival and from any analytics sink; and access is restricted to the Safety Worker's service account. `chat.telemetry` carries **aggregate metadata only** — length, latency, emoji count — never text.

### 10.3 Erasure

A deletion request must reach every copy. This is the requirement most likely to be discovered too late, because Cassandra tombstones and topic retention both resist ad-hoc deletion.

The design that makes it tractable:

1. **Bounded event retention** (24 h / 7 d) means the bus self-heals — no erasure logic is needed there, only the wait.
2. **Message deletion by partition**, not by row. Conversations are enumerable from `conversations_by_user`, and each is a bounded set of partitions to delete.
3. **`users` is tombstoned, not dropped.** Identifiers are replaced by a random opaque id, `phone_hash` is nulled, vectors are deleted. `match_history` and `reports` retain the opaque id so safety records survive — which DPDP permits, and which is necessary so a banned user cannot erase and re-register cleanly.
4. **A 30-day grace period** before irreversible steps, which also covers accidental deletion.

### 10.4 The end-to-end encryption question

End-to-end encryption is incompatible with server-side moderation. For a product whose defining risk is harassment between strangers who have never met, and where the safety model depends on inspecting content, **server-side moderation wins**. Transport is TLS; storage is encrypted at rest; message bodies are readable by the moderation pipeline and by no one else.

This is a deliberate trade-off and should be stated plainly in the privacy policy rather than left ambiguous. Users are entitled to know that messages are scanned for safety, and saying so openly is also the strongest deterrent the system has.

### 10.5 Other DPDP obligations

- **Consent notice** at registration, itemised by purpose (matching, safety, personalisation) and independently withdrawable.
- **Data minimisation on location** — the H3 index is stored, raw GPS never is, and it lives 15 minutes. This was already correct in v1 and is one of its genuinely strong decisions.
- **Grievance officer** designated and contactable in-app.
- **Breach notification** procedure defined before launch, not after.

---

## 11. End-to-end workflows

### 11.1 Registration and profile creation

**Standard path.** Client posts registration to the gateway → Identity Core creates the `users` row from date of birth (under-18 refused, §8.4) → user selects taste tags → Identity Core projects tags into 16-dimensional normalised trait vectors → `user_vectors` written with NULL for every skipped category → account is active for matching, restricted from reveal until verification.

**Premium AI path (deferred).** Client opens a session with the AI Profile Builder → LLM conducts a conversational interview → Pydantic enforces schema extraction → subjective embeddings generated → payload forwarded to Identity Core for persistence.

Note the constraint: embeddings from this path cannot enter the matching engine at their native dimensionality without invalidating §6.6's capacity model. They must be projected down to the 16-dimensional space, or the engine must move to ANN. This is the main reason the AI builder is deferred rather than parallel — it is an engine change wearing an onboarding costume.

### 11.2 Matchmaking

1. Client sends coordinates. Pooling converts to an H3 res-6 index; raw GPS is discarded immediately and never persisted (P4).
2. Identity Core supplies vectors and filters. A self-contained candidate payload is written to `q:payload:{user_id}` and the user id is added to `q:h3:6:{hex}` scored by enqueue time.
3. The matching worker compares the arrival against the current queue across `gridDisk(origin, 1)` — hard filters first, then the coverage-discounted score (§6.3).
4. The best candidate above θ triggers the Lua claim script (§6.5). Failure re-enqueues both at their original scores.
5. On success a `conversations` row and two `conversation_members` rows are created with fresh `participant_id`s and aliases, and `match.created` is emitted.
6. Unmatched users advance through the roll-up ladder (§6.1) as their stage timers elapse.

### 11.3 Blind chat

Chat engine admits both participants on `match.created`. Each frame then flows:

```
readPump → decode envelope → Layer 0 filter (inline, <1 ms)
   ├─ severe hit → error to sender, no persist, no broadcast, record
   └─ pass → dedup check → persist → ack sender → hub.Broadcast
                                        ├─→ moderation.candidate (async NLP)
                                        └─→ chat.telemetry (aggregates only)
```

Telemetry drives `own_chat_style_vector` updates in Identity Core. Message text never enters the telemetry topic (§10.2).

### 11.4 Reveal and outcomes

Gate conditions met (§7.7) → `reveal.prompt` to both → responses collected without disclosure between them → mutual accept unlocks profiles over the socket and emits `match.revealed`; any decline or timeout closes the conversation with a coarse reason and emits `match.rejected`, which drives the asymmetric cooldown of §9.2 and the seen-set write of §6.7.

---

## 12. Observability

### 12.1 Service level objectives

| Metric | Target |
|:--|:--|
| Message fanout latency, p99 (persist → peer socket write) | < 150 ms |
| Time to first match, p50 | < 20 s |
| Time to first match, p95 | < 90 s |
| Match failure rate (claim contention, post-claim errors) | < 0.5 % |
| WebSocket unexpected disconnect rate | < 2 % / hour |
| Sync replay volume | < 1 % of delivered messages |
| Layer 0 filter latency, p99 | < 1 ms |
| Moderation verdict lag, p95 | < 5 s |
| Moderation false-positive rate (sampled, human-audited) | < 2 % |

### 12.2 Instrumentation that earns its place

- **Queue depth and age per active hex.** The single most diagnostic matchmaking metric — it tells you whether the resolution choice (§6.1) is right, and it is the first thing to check when time-to-match regresses.
- **Roll-up stage distribution.** If most users reach stage 2, resolution 6 is still too fine for that region.
- **Score distribution of accepted vs declined matches.** The only feedback loop that can tune θ and the weights in §6.3. Log the full score breakdown per match, per category.
- **Coverage distribution.** How complete are profiles actually? Directly determines whether γ is set sensibly.
- **`send` channel drop rate per pod.** Rising drops mean the buffer or the fanout is undersized before users report anything.
- **Moderation queue age.** A review queue growing faster than it is drained is a safety incident in slow motion.

Structured logging throughout, with `conversation_id` and `participant_id` as correlation keys — never `user_id` in application logs, which would recreate in the log pipeline exactly the linkage P1 removes from the wire.

---

## 13. Delivery plan

Ordered so each phase is independently demonstrable and each builds on a verified foundation. Estimates assume two to three engineers.

| Phase | Duration | Deliverable | Exit criterion |
|:--|:--|:--|:--|
| **0 — Skeleton** | 2–3 wks | Go service, Postgres, Redis, config, CI. WebSocket echo → two-client chat in one conversation. Store interfaces + `memory` and `postgres` implementations. Sync and idempotency. | Two devices exchange messages; killing one mid-conversation loses nothing after reconnect |
| **1 — Matching** | 3–4 wks | H3 res-6 pooling, `gridDisk`, incremental matching loop, coverage-discounted scoring, Lua claim protocol, roll-up ladder, seen-sets | Two strangers with no prior state are matched and land in a working conversation; concurrency test shows zero double-matches |
| **2 — Identity** | 2–3 wks | Spring Boot Identity Core, gateway, JWT + ticket flow, profile and vector CRUD, reveal state machine, cooldown enforcement | Full loop: register → profile → match → chat → reveal → cooldown |
| **3 — Safety** | 2–3 wks | Layer 0 inline filter, report and block flows, review queue and admin surface, ban enforcement, age gate | Every safety path in §8 exercised end to end, including appeal |
| **4 — Learning** | 2 wks | Telemetry pipeline, chat-style vectors, score/outcome logging, dashboards | Score distributions visible; θ tunable from data |
| **5 — Scale** | on demand | Kafka, Cassandra, service split, ANN matching, AI Profile Builder | Each item gated on the metric in §4.2, not on the calendar |

**Phases 0 and 1 run against stubs, not against nothing.** Their exit criteria involve authenticated sockets and scored matches, both of which nominally belong to Identity Core and the Gateway — built in Phase 2. The resolution is that Phase 0 ships a development-mode auth stub behind the same `auth` interface (§7.4) and seeded fixture users with pre-computed vectors; Phase 2 replaces the stub with the real gateway ticket flow and live vector reads, changing no call sites. Building matching before identity is deliberate: matching quality is the risk worth retiring first, and it can be evaluated against fixtures.

**Phase 1's scorer includes the style term structurally but weighted at zero,** since no telemetry exists to populate `own_chat_style_vector` until Phase 4. The confidence weighting of §6.3 handles this without a code path of its own — `style_sample_count` is 0 for every user, so $w_{\text{style}}^{\text{eff}} = 0$ and coverage renormalises. Phase 4 turns on the pipeline that makes the term non-zero; the scoring code does not change.

**Phase 3 is not optional and must not be deferred past launch.** It is placed after the core loop only because it needs a working conversation to protect. Shipping phases 0–2 to real users without it is the one sequencing mistake this plan cannot absorb.

---

## 14. Appendices

### 14.1 Repository layout

```
blind-dating-app/
├── cmd/
│   ├── realtimed/main.go          # wiring only: config → deps → server
│   └── migrate/main.go
│
├── internal/
│   ├── config/config.go           # the only place os.Getenv appears
│   │
│   ├── chat/
│   │   ├── domain/                # ← core. imports no sibling.
│   │   │   ├── conversation.go    #   Conversation, Participant, reveal FSM
│   │   │   ├── message.go         #   Message, ContentType, Cursor
│   │   │   ├── ports.go           #   MessageStore, ConversationStore,
│   │   │   │                      #     ReadStateStore, Broadcaster, IDGen, Clock
│   │   │   ├── service.go         #   SendMessage, Sync, MarkRead, RespondReveal
│   │   │   └── errors.go
│   │   ├── transport/ws/
│   │   │   ├── handler.go         #   upgrade, origin check, ticket auth
│   │   │   ├── client.go          #   readPump / writePump / send chan
│   │   │   ├── envelope.go        #   wire codec
│   │   │   ├── router.go          #   map[string]HandlerFunc
│   │   │   └── handlers.go
│   │   ├── hub/
│   │   │   ├── hub.go             #   registry
│   │   │   ├── local.go           #   Broadcaster, single process
│   │   │   └── redis.go           #   Broadcaster, cross-pod
│   │   └── store/
│   │       ├── postgres/          #   launch
│   │       ├── cassandra/         #   empty until §5.2 migration
│   │       └── memory/            #   tests
│   │
│   ├── matching/
│   │   ├── domain/                #   scoring, filters, roll-up ladder
│   │   ├── spatial/               #   H3 wrapper, gridDisk, parent walk
│   │   ├── queue/                 #   Redis ZSET + claim Lua
│   │   └── worker/                #   arrival loop + periodic sweep
│   │
│   ├── pooling/                   #   GPS → H3 ingestion
│   ├── safety/
│   │   ├── inline/                #   Aho-Corasick, exfil regex (Layer 0)
│   │   └── client/                #   Safety Worker RPC
│   ├── auth/
│   │   ├── token.go               #   JWT verification
│   │   └── ticket.go              #   single-use WS ticket
│   ├── presence/redis.go          #   online / typing, TTL keys only
│   ├── events/                    #   EventBus iface + streams/kafka impls
│   └── platform/                  #   db, redis, logger, otel — no business logic
│
├── api/
│   └── ws-protocol.md             # §7.3 — the contract for web + mobile
├── migrations/
│   ├── postgres/
│   └── cassandra/
├── test/
│   ├── integration/               # testcontainers: real Postgres + Redis
│   └── load/                      # N sockets, fanout latency, claim contention
├── deploy/
├── docs/
│   └── ARCHITECTURE.md            # this document
└── Makefile
```

**Deliberately absent:** `models/`, `utils/`, `helpers/`, `common/`. These begin as convenience and become the package everything imports, which produces import cycles and a domain layer secretly coupled to the HTTP framework. A helper used by one package lives in that package; genuine shared infrastructure goes in `platform/` under a specific name.

Grouping is by feature first (`chat/`, `matching/`), then by layer within it. Adding `internal/payments/` later follows the same shape and stays independent.

### 14.2 Configuration

No `.env` parsing exists in the Go standard library. The pattern: `godotenv` for local development, `caarlos0/env` for typed parsing, one struct loaded once at boot.

```go
type Config struct {
    AppEnv   string `env:"APP_ENV" envDefault:"development"`
    HTTPAddr string `env:"HTTP_ADDR" envDefault:":8080"`

    PostgresDSN string `env:"POSTGRES_DSN,required"`
    RedisAddr   string `env:"REDIS_ADDR" envDefault:"localhost:6379"`
    JWTSecret   string `env:"JWT_SECRET,required"`

    WSTicketTTL    time.Duration `env:"WS_TICKET_TTL" envDefault:"30s"`
    WSPingInterval time.Duration `env:"WS_PING_INTERVAL" envDefault:"25s"`
    WSSendBuffer   int           `env:"WS_SEND_BUFFER" envDefault:"64"`

    MatchBaseResolution int           `env:"MATCH_BASE_RESOLUTION" envDefault:"6"`
    MatchThreshold      float64       `env:"MATCH_THRESHOLD" envDefault:"0.60"`
    MatchCoverageGamma  float64       `env:"MATCH_COVERAGE_GAMMA" envDefault:"0.4"`
    MatchMinCoverage    float64       `env:"MATCH_MIN_COVERAGE" envDefault:"0.25"`
    ClaimTTL            time.Duration `env:"CLAIM_TTL" envDefault:"30s"`

    RevealMinPerSide int           `env:"REVEAL_MIN_PER_SIDE" envDefault:"12"`
    RevealMinElapsed time.Duration `env:"REVEAL_MIN_ELAPSED" envDefault:"5m"`
    DeclineCooldown  time.Duration `env:"DECLINE_COOLDOWN" envDefault:"2h"`
    DeclineBudget    int           `env:"DECLINE_BUDGET" envDefault:"8"`
}
```

`os.Getenv` appears exactly once in the codebase, inside `config`. Everything else receives a `Config` or a narrow slice of it as a constructor argument. Config errors then surface at startup rather than on the first request that touches an unset variable, and tests construct a `Config` literal without touching the environment.

The struct above is illustrative, not exhaustive: it carries the constants that gate behaviour early. Every other tuning value in this document — the reveal median-length gate, the prompt deadline, the re-queue delay, `n_full`, the seen-set resurface windows, the read deadline, presence and typing TTLs, the dedup TTL, the sweep interval, suspension length — belongs in the same struct as its feature lands. The rule is that no tuning number is ever a literal in business logic.

Commit `.env.example` with every key present and secrets replaced by placeholders. Never ship a `.env` in production; `godotenv.Load()` finding nothing is the expected path there.

### 14.3 Open decisions

| # | Decision | Owner | Blocks |
|:--|:--|:--|:--|
| D1 | Tag taxonomy and the projection producing 16-dim trait vectors | Product + ML | Phase 1 |
| D2 | Identity verification vendor (liveness check) | Product | Phase 3 |
| D3 | Multilingual toxicity model, and the romanised-Hindi evaluation set | ML | Phase 3 |
| D4 | Photo storage, CDN, and access control at reveal | Backend | Phase 2 |
| D5 | Push notification path for matches while the app is backgrounded | Mobile | Phase 2 |
| D6 | Whether declines are disclosed as "match ended" vs "they moved on" | Product | Phase 2 |
| D7 | Launch geography — determines whether res 6 or res 5 is the right base | Product | Phase 1 |

### 14.4 Summary of substantive changes from v1

**Corrected:** the scoring formula's sparse-profile inversion and its NaN case; the missing atomic claim; the Redis ZSET member choice; the H3 resolution and the absent neighbour search; the capacity model's dimensional assumption; the cooldown enforcement contradiction and its unjust symmetry; Cassandra partition growth; the verification stub's default; the gameable reveal gate.

**Added:** age verification; user-initiated reporting and blocking; the inline synchronous safety layer and human review path; reconnect and cursor sync; repeat-match prevention; retention, erasure and DPDP handling; the incremental matching loop; confidence weighting on learned style vectors; SLOs and the instrumentation that serves them.

**Deferred, not deleted:** Kafka, Cassandra, the full seven-service split, and the AI Profile Builder — each behind an interface, each with a named promotion trigger in §4.2.

**Retained unchanged, because it was right:** anonymous participant identity, zero-database matchmaking, H3 spatial pooling with hierarchical roll-up, dynamic weight normalisation for missing categories (in corrected form), storing H3 indices rather than raw GPS, and the separation of I/O-bound from CPU-bound work.
=======
# System Architecture & Technical Specification: Real-Time Blind Matchmaking Platform

## 1. Executive Summary

This document outlines the architecture for a synchronous, real-time blind dating application. Users are matched based on multidimensional trait vectors (Music, Books, Travel, Chat Style) and placed into an anonymous chat room. Profiles (photos, names, detailed bios) remain locked until an interaction threshold is reached, at which point users are prompted to mutually reveal. Rejecting a match triggers a strict 24-hour cooldown penalty enforced by the client.

The system utilizes a polyglot microservices architecture designed for zero-database matchmaking, geo-spatial sharding, asynchronous AI moderation, and high-concurrency WebSocket connections.

---

## 2. Microservices Topology

The system is decomposed to isolate I/O-bound tasks (API requests, LLM processing) from CPU-bound tasks (vector mathematics, WebSocket routing).

| Service                        | Technology Stack        | Primary Responsibilities                                                                                                                                    |
|:------------------------------ |:----------------------- |:----------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **1. API Gateway**             | Spring Cloud Gateway    | Client entry point, JWT authentication, rate limiting, and blocking requests if a user is under an active cooldown.                                         |
| **2. User & Profile Core**     | Spring Boot (Java)      | Manual profile CRUD, fetching vectors from PostgreSQL, dispatching matchmaking requests, and handling the Anti-Catfish verification stub.                   |
| **3. AI Profile Builder (V2)** | Python (FastAPI)        | Ad-hoc premium service. Manages LLM multi-turn onboarding, dynamic entity extraction (via Pydantic), and subjective text embedding generation.              |
| **4. Spatial Pooling Service** | Golang                  | Stateless ingestion service. Converts user GPS coordinates to Uber H3 indices and pushes self-contained payloads into Redis queues.                         |
| **5. Matching Engine**         | Golang                  | Background worker pool. Polls Redis queues, computes in-memory $O(N^2)$ dynamic vector similarity, handles H3 hierarchical roll-up, and emits match events. |
| **6. Real-Time Chat Engine**   | Golang                  | High-concurrency WebSocket server. Streams messages to Cassandra, manages the "Reveal" state machine, and publishes chat telemetry for analytics.           |
| **7. Moderation & Safety**     | Python (FastAPI/Celery) | Asynchronously consumes chat streams from Kafka. Executes high-speed dictionary/regex filtering and NLP toxicity classification to detect harassment.       |

---

## 3. Data Architecture & Storage Strategy

### A. PostgreSQL (The Source of Truth)

Stores permanent user data, dynamic profile fields, and multidimensional vectors. It **does not** store real-time location (H3 indices), ensuring the DB is not bogged down by ephemeral state updates.

* **`users` Table:**
  * `user_id` (UUID, PK)
  * `gender`, `target_gender`, `age` (Indexed for Layer 1 hard filters)
  * `is_verified` (Boolean for catfish prevention stub)
  * `cooldown_until` (Timestamp; passed to client on login to disable matchmaking UI)
  * `profile_attributes` (JSONB; unstructured strings for UI rendering)
* **`user_vectors` Table:**
  * `user_id` (UUID, FK)
  * `music_vector`, `books_vector`, `travel_vector`, `cinema_vector` (`vector` types via `pgvector`)
  * `own_chat_style_vector` (Derived from user's telemetry: verbosity, sentiment, response time)
  * `preferred_chat_style_vector` (Rolling average of partners the user has previously accepted)

### B. Apache Cassandra (Chat Log Persistence)

Stores high-throughput, write-heavy chat streams.

* **Partitioning:** Data is partitioned by `match_id` to optimize sequential reads for chat history, clustered by `message_timestamp`.

### C. Redis (Zero-DB Matchmaking State)

To achieve extreme matchmaking throughput, the system uses **Zero-Database Matchmaking**. When a user requests a match, the Spring Boot core fetches their vectors from PostgreSQL and sends a self-contained JSON payload to the Golang Pooling Service, which drops it into a Redis Sorted Set (`ZSET`).

* **Key Format:** `queue:h3:<resolution>:<hex_id>`
* **Score:** `unix_timestamp_joined` (prioritizes oldest waiters)
* **Value Payload:**
  
  ```json
  {
    "user_id": "uuid",
    "gender": "M",
    "target": "F",
    "vectors": {
      "music": [0.1, 0.4, 0.7],
      "books": [0.8, 0.2, 0.1],
      "travel": [0.5, 0.9, 0.3],
      "chat_style": [0.3, 0.1, 0.6]
    }
  }
  ```

### D. Apache Kafka (Event Bus)

Decouples heavy processing from real-time paths.

* **Topics:** 
  * `match-created`: Consumed by Chat Engine to open WebSockets.
  * `match-rejected`: Consumed by Spring Boot to trigger 24-hour cooldown updates.
  * `chat-telemetry`: Consumed by Spring Boot to asynchronously update chat style vectors.
  * `chat-moderation-stream`: Carries every raw message payload for asynchronous NLP analysis.
  * `user-flagged`: Emitted when harassment is detected.

---

## 4. Matchmaking Algorithm & Logic

### 4.1. Spatial Pooling & Hierarchical Roll-Up

1. **Ingestion:** User GPS is converted to an H3 Resolution 8 hex ID (~0.7 km²). The payload is added to the corresponding Redis queue.
2. **Worker Loop:** The Golang Matching Engine polls active queues.
3. **Roll-Up:** If a user remains unmatched past a configured time window (e.g., 30 seconds), the engine automatically shifts them to the parent H3 Resolution 7 queue (~5 km²) and slightly lowers the acceptable similarity threshold, ensuring isolated users still find matches.

### 4.2. Dynamic Weight Normalization (Handling Missing Data)

Users are not penalized if they skip a profile section (e.g., neither user filled out "Books"). The system dynamically re-weights the active matrices based on shared data.

Let $K$ be the set of all vector categories (music, books, travel, etc.), each with a baseline weight $w_k$ where $\sum w_k = 1.0$.
Let $I_k$ be an indicator variable where $I_k = 1$ if **both** users have data for category $k$, and $I_k = 0$ if either user is missing it.

The dynamic hybrid score is computed in-memory by the Golang worker as:

$$ \text{Match Score}(A, B) = \frac{\sum_{k \in K} I_k \cdot w_k \cdot \text{CosineSim}(\mathbf{V}_k^A, \mathbf{V}_k^B)}{\sum_{k \in K} I_k \cdot w_k} $$

*Note: The Chat Style vectors use a dual-sided preference calculation: averaging how A's style fits B's preference, and how B's style fits A's preference.*

### 4.3. Concurrency Limits

Because vector math is executed in-memory via goroutines, the time complexity per hex is $O(N^2)$. A single worker thread handles up to ~5,000 active users in a single hex queue (yielding ~12.5M comparisons) in approximately 1 second. The worker pool scales horizontally to evaluate hundreds of active hexes concurrently.

---

## 5. End-to-End System Workflows

### Flow 1: Profile Creation & Verification

* **V1 (Standard):** Mobile client POSTs form data to Spring Boot -> Spring Boot vectorizes static traits -> Writes to PostgreSQL. Hits the verification stub, setting `is_verified = true`.
* **V2 (Premium AI):** Mobile client establishes a session with the FastAPI service -> LLM conducts a conversational interview -> Pydantic enforces schema extraction -> FastAPI generates subjective embeddings -> Forwards final payload to Spring Boot for DB persistence.

### Flow 2: Blind Chat, Analytics, and Moderation

* Match is identified by Golang Engine -> Engine pops users from Redis and fires `match-created` to Kafka.
* Golang Chat Service opens WebSocket room for both clients.
* **Persistence:** Every message is written to Cassandra.
* **Telemetry:** Chat Service extracts metadata (length, response delay, emoji count) and fires events to `chat-telemetry`. Spring Boot consumes this to update the users' `own_chat_style` vectors.
* **Asynchronous Moderation:** A parallel Kafka consumer (Python Moderation Service) evaluates the `chat-moderation-stream`. It applies a multi-layered check: a high-speed dictionary filter followed by an NLP toxicity model. If harassment is detected, a `user-flagged` event is published. Spring Boot bans the user in PostgreSQL, and the Golang Chat Service forcibly terminates the WebSocket connection.

### Flow 3: The Reveal & Cooldown Penalty

* The Chat Service tracks the interaction index (e.g., 25 total messages exchanged).
* Upon threshold, the server broadcasts `REVEAL_PROMPT`.
* **If Mutual Accept:** Full profiles/photos are unlocked over the socket. Both users' `preferred_chat_style_vector` attributes are recalibrated to include the accepted partner's style.
* **If Single/Mutual Reject:** WebSocket terminates. A `match-rejected` event is fired. Spring Boot sets `cooldown_until = NOW() + 24H` for both users in PostgreSQL. The client app observes this timestamp and disables the matchmaking UI.
>>>>>>> 98f648fec78a2a7283e5f813702d6e8bdb883d7f:docs/history/01b_Technical_Specification_Real-Time_Blind_Matchmaking_Platform.md
