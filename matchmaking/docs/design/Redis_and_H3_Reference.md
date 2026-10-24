# Redis & H3 Reference — Matchmaking Services

Every Redis command and H3 function used by the Spatial Pooling Service and the Matching Engine, why it was chosen, and the traps.

Library versions: `github.com/redis/go-redis/v9`, `github.com/uber/h3-go/v4`.

---

# Part 1 — Redis

## 1.1 Connection & server

### PING
```go
rdb.Ping(ctx).Err()
```
Liveness check. Used once at boot so a bad `REDIS_ADDR` fails the deploy instead of failing the first user request.

### TIME
```go
t, err := rdb.Time(ctx).Result()   // returns time.Time
joinedAt := t.Unix()
```
Returns the **Redis server's** clock as `[seconds, microseconds]`.

**Why it matters.** ZSET scores are join timestamps. Multiple pooling instances each have their own system clock, and a few seconds of NTP drift is normal. If each stamped `time.Now()`:

- `ZRANGE 0 N` ("oldest first") stops being true — a user on a fast clock sorts behind someone who joined later.
- `attempt = floor((now − joined_at) / tick) + 1` is computed from a number the engine did not produce, so users sit at the wrong score floor.

One Redis, one clock, scores comparable by construction.

Called **once per join**. Never on re-attach — that path reads the existing score with `ZSCORE`.

---

## 1.2 Strings

### SET with NX and EX
```go
ok, err := rdb.SetNX(ctx, key, value, ttl).Result()   // ok == false if it existed
rdb.Set(ctx, key, value, ttl)                          // unconditional
```
| Option | Meaning |
|---|---|
| `NX` | only set if the key does **not** exist |
| `EX` | expire after N seconds |

`SetNX` is a **lock**, not a check-then-act. The alternative — `EXISTS` then `SET` — has a race window between the two commands where another request can slip in. One command has no window.

Used for:

| Key | Purpose |
|---|---|
| `searching:{user_id}` | join lock; failure means re-attach (§2.2) |
| `claim:{user_id}` | engine's pair claim, TTL 10s |
| `prompted:{user_id}` | stops EXHAUSTED re-publishing every tick |
| `maxk_seen:{user_id}` | records that k=max was actually evaluated |
| `delivered:{session_id}` | suppresses a redundant push notification |

Every one of these carries a TTL. A lock without an expiry is a lock a crashed process holds forever.

### GET
```go
blob, err := rdb.Get(ctx, key).Bytes()
if errors.Is(err, redis.Nil) { /* key absent — NOT an error */ }
```
**The `redis.Nil` trap.** go-redis returns the sentinel error `redis.Nil` when a key does not exist. Treating it as a failure makes every cache miss look like an outage. Check it explicitly on every `GET`, `ZSCORE`, and similar.

Use `errors.Is`, not `==`, so wrapped errors still match.

`.Bytes()` avoids a string→[]byte copy before `json.Unmarshal`. `.Result()` gives a string if you want one.

### MGET
```go
vals, err := rdb.MGet(ctx, keys...).Result()   // []interface{}
for _, v := range vals {
    str, ok := v.(string)   // nil interface for a missing key
    if !ok { continue }
}
```
Bulk read in one round trip. The engine's gather step reads up to 500 payloads this way.

Returns `[]interface{}` because entries can be `nil`. The comma-ok type assertion returns `false` instead of panicking, which is how missing keys get skipped.

Order matches the key order, so index alignment is safe — but **do not rely on it after skipping nils**; carry the ID in the payload instead (which `QueuePayload.UserID` does).

### DEL
```go
rdb.Del(ctx, key1, key2)
```
Variadic; deletes several keys in one round trip. Idempotent — deleting a missing key is not an error, it just returns 0.

### EXISTS
```go
n, err := rdb.Exists(ctx, key).Result()   // count, not bool
```
Returns how many of the given keys exist. `n > 0` for a single key.

Used to gate `POST /pool/overnight` on `prompted:{user_id}`, and by the Notification Service on `delivered:{session_id}`.

### TTL
```go
d, err := rdb.TTL(ctx, key).Result()
```
Remaining life. `-1` means no expiry set, `-2` means the key is gone. Debugging tool mostly.

---

## 1.3 Sorted sets (ZSET)

The core data structure. A ZSET is a set of unique members, each with a `float64` score, permanently kept in score order. That ordering is free — you never sort anything.

Score is a double, which represents integers exactly up to 2^53, so Unix seconds are safe.

### ZADD
```go
rdb.ZAdd(ctx, key, redis.Z{Score: float64(joinedAt), Member: userID})
```
Adds a member, or updates the score of one that already exists.

Variants that matter:

| Call | Behaviour |
|---|---|
| `ZAdd` | add or update |
| `ZAddNX` | only add if the member is **new** — never touch an existing score |
| `ZAddXX` | only update an **existing** member — never add |
| `ZAddGT` | update only if the new score is greater |

`ZAddNX` registers a hex in `mm:work` without resetting an already-scheduled poll time. `ZAddXX` renews a work lease without resurrecting a hex that was removed.

**Members are immutable identities.** You cannot edit a member; changing one byte inserts a different member. This is why the payload lives in `payload:{user_id}` and the member is just the user ID (§3.3) — otherwise `ZREM` would require reproducing the exact JSON bytes.

### ZREM
```go
rdb.ZRem(ctx, key, userID)
```
Removes by exact member. Idempotent.

**Redis deletes the key automatically when the last member is removed.** That gives lazy queue lifecycle for free — you never create or destroy queues, presence defines them. It is also the source of the empty-queue race in §5, which the Lua guard exists to close.

### ZSCORE
```go
score, err := rdb.ZScore(ctx, key, userID).Result()
if errors.Is(err, redis.Nil) { /* not in this queue */ }
```
O(1) lookup of one member's score. This is what makes re-attach O(1) instead of an O(n) scan.

### ZRANGE
```go
ids, err := rdb.ZRange(ctx, key, 0, n-1).Result()
```
Members by rank, **ascending score** — so index 0 is the oldest waiter.

Indices are inclusive on both ends: `ZRange(0, 499)` returns 500 entries. `-1` means last, so `ZRange(0, -1)` is everything.

`ZRangeWithScores` returns `[]redis.Z` when you need scores too.

The engine's oldest-N cap (§6 step 3) is exactly this call.

### ZRANGEBYSCORE
```go
rdb.ZRangeByScore(ctx, key, &redis.ZRangeBy{
    Min: "-inf", Max: strconv.FormatInt(now, 10), Offset: 0, Count: 1,
})
```
Members within a score range. Used on `mm:work` to find hexes whose next-due time has passed.

`Min`/`Max` are strings so they can carry `-inf`, `+inf`, and the `(` exclusive prefix.

### ZCARD
```go
n, err := rdb.ZCard(ctx, key).Result()
```
Member count. Feeds the queue-depth metric (§13).

---

## 1.4 Pipelines

```go
pipe := rdb.TxPipeline()
pipe.Set(ctx, k1, v1, ttl)          // queued, not sent
pipe.ZAdd(ctx, k2, z)               // queued, not sent
_, err := pipe.Exec(ctx)            // one round trip
```

| | `Pipeline()` | `TxPipeline()` |
|---|---|---|
| Round trips | 1 | 1 |
| Wrapped in MULTI/EXEC | no | yes |
| Other clients can interleave | yes | no |

**Neither gives you rollback.** MULTI/EXEC means "these run consecutively with nothing between them", not "all or nothing". A command that fails does not undo the others.

Commands added to a pipeline do not execute until `Exec`. Reading a command's result before that returns nothing useful.

---

## 1.5 Lua scripting

```go
var emptyCheck = redis.NewScript(`
    if redis.call('ZCARD', KEYS[1]) == 0 then
        return redis.call('ZREM', KEYS[2], ARGV[1])
    end
    return 0
`)

n, err := emptyCheck.Run(ctx, rdb, []string{queueKey, workKey}, hex).Int()
```

Lua runs **atomically** on the server — nothing interleaves, across any number of keys. This is the only way to make a multi-key read-then-write safe.

`KEYS` is 1-indexed (Lua convention). Declare every key there, never build key names inside the script, or Redis Cluster cannot route it.

`NewScript` uses `EVALSHA` with automatic fallback to `EVAL` on a cache miss, so the script body travels the wire once.

Used for:
- The empty-queue guard (§5): check emptiness and deregister the hex as one operation.
- Work leasing (§6 step 1): find a due hex and extend its lease as one operation.

**Keep scripts short.** Redis is single-threaded; a slow script blocks every other client.

---

## 1.6 Pub/Sub

```go
ps := rdb.Subscribe(ctx)                      // one dedicated connection
ps.Subscribe(ctx, "notify:user-abc")          // on join
ps.Unsubscribe(ctx, "notify:user-abc")        // on leave
for msg := range ps.Channel() { ... }

rdb.Publish(ctx, "notify:user-abc", jsonBytes) // from the engine
```

**Fire and forget.** `PUBLISH` returns the number of subscribers that received it; with zero subscribers the message is simply dropped. No queue, no retry, no persistence.

That is acceptable here only because Kafka `session-created` is the durable record (§6.1). Pub/Sub is a latency optimisation, never a system of record.

**One PubSub per instance, not per user.** A connection in subscribe mode cannot serve normal commands, so each `Subscribe()` call allocates a dedicated TCP connection. Per-user subscription would mean 10,000 connections at 10,000 searchers, against a default `maxclients` of 10,000. Instead: one PubSub, channels added and removed dynamically, and an in-process `map[userID]chan` routes messages to the right SSE stream.

`ps.Channel()` has a bounded internal buffer. A slow consumer drops messages — another reason the durable record lives in Kafka.

---

## 1.7 Command summary

| Command | go-redis | Where |
|---|---|---|
| PING | `Ping` | boot |
| TIME | `Time` | join — score stamp |
| SET NX EX | `SetNX` | join lock, claim, prompted, maxk_seen, delivered |
| SET EX | `Set` | payload |
| GET | `Get` | payload read |
| MGET | `MGet` | engine gather |
| DEL | `Del` | leave, commit |
| EXISTS | `Exists` | `/overnight` gate |
| ZADD | `ZAdd`, `ZAddNX`, `ZAddXX` | enqueue, work registry, lease |
| ZREM | `ZRem` | leave, commit, deregister |
| ZSCORE | `ZScore` | re-attach |
| ZRANGE | `ZRange` | oldest-N cap |
| ZRANGEBYSCORE | `ZRangeByScore` | lease due hexes |
| ZCARD | `ZCard` | metrics, empty check |
| MULTI/EXEC | `TxPipeline` | enqueue, dequeue |
| EVALSHA | `NewScript().Run` | empty-queue guard, leasing |
| SUBSCRIBE | `Subscribe` | SSE notification path |
| PUBLISH | `Publish` | engine → pooling |

---

# Part 2 — Uber H3

H3 tiles the globe in hexagons at 16 resolutions. Resolution 7 is the choice here: ~5.2 km² per cell, ~1.2 km edge (§1).

`h3-go` is a **cgo** binding to the C library, so a 64-bit C toolchain is required to build it.

## 2.1 Types

| Type | What it is |
|---|---|
| `h3.LatLng` | a coordinate pair, degrees |
| `h3.Cell` | a cell index — a `uint64` underneath |

`Cell` prints as 15 hex characters, e.g. `871f0d48affffff`. That string form is what goes into Redis keys and the payload.

## 2.2 Functions

### NewLatLng
```go
ll := h3.NewLatLng(26.1445, 91.7362)   // latitude first
```
Latitude before longitude. Reversing them is silent — you get a valid cell somewhere wrong.

### LatLngToCell
```go
cell, err := h3.LatLngToCell(ll, 7)
```
The core conversion. Signature varies across v4 minor versions — some return `(Cell, error)`, some just `Cell`. Check with `go doc github.com/uber/h3-go/v4 LatLngToCell`.

Deterministic: same input, same output, forever.

### Cell.String / IndexFromString
```go
hex := cell.String()
back := h3.Cell(h3.IndexFromString(hex))
```
**`IndexFromString` does not validate.** Garbage input yields cell 0, not an error. Always follow it with `IsValid`, or a corrupt payload silently sends the engine searching a cell that does not exist.

### Cell.IsValid
```go
if !cell.IsValid() { /* reject */ }
```

### GridDisk
```go
cells, err := h3.GridDisk(origin, k)
```
Every cell within grid distance `k` — a **filled disk**, not a ring. Sizes: k=0 → 1, k=1 → 7, k=2 → 19. The general form is `3k² + 3k + 1`.

To get an exact ring, difference successive disks:

```
ring(k) = disk(k) − disk(k−1)
```

Ring sizes are then 1, 6, 12, 18… (`6k` for k ≥ 1). This grouping is required because §7.3's distance penalty is indexed by ring, so gather must preserve which ring each candidate came from rather than flattening them.

**Pentagons:** 12 cells at each resolution are pentagons, not hexagons. Around them `GridDisk` returns fewer neighbours and some builds pad with zero values. Skip anything failing `IsValid`. Almost all pentagons sit in open ocean by design, so this path essentially never fires — which is exactly why it must not panic when it does.

### GridDistance
```go
d, err := h3.GridDistance(a, b)
```
Cells between two indices. Used for the symmetry rule (§8): a pair forms only if both users' current k covers the distance between them.

**Can genuinely fail** — it is undefined across pentagon boundaries. Treat an error as "too far to pair", never as a crash.

### Not used, but worth knowing
`CellToParent` / `CellToChildren` — the hierarchical roll-up API. Deliberately unused: hexagons cannot tile hexagons, so parents do not cleanly contain children, and roll-up expands toward an arbitrary parent centroid rather than radially around the user (§1, decision 23).

## 2.3 Resolution table

| Res | Avg area | Avg edge | Feel |
|---|---|---|---|
| 5 | ~252 km² | ~8.5 km | city / metro — used for the overnight batch |
| 6 | ~36 km² | ~3.2 km | district |
| **7** | **~5.2 km²** | **~1.2 km** | **neighbourhood cluster — live matching** |
| 8 | ~0.74 km² | ~0.46 km | single neighbourhood — rejected as too small |

Reach at res 7: k=0 ≈ 1.2 km, k=1 ≈ 3–4 km, k=2 ≈ 6 km.

## 2.4 Function summary

| Function | Returns | Where |
|---|---|---|
| `NewLatLng` | `LatLng` | join |
| `LatLngToCell` | `Cell` (± error) | join — derives the queue key |
| `Cell.String` | `string` | key building, payload |
| `IndexFromString` | `Cell` (**unvalidated**) | engine — parsing stored hex |
| `Cell.IsValid` | `bool` | after every parse |
| `GridDisk` | `[]Cell` | k-ring gather |
| `GridDistance` | `int` (± error) | symmetry rule |

---

# Part 3 — Traps worth rereading

1. **`redis.Nil` is not an error.** Check it on every `GET` and `ZSCORE`.
2. **ZSET members are immutable.** You cannot edit one; you replace it. Hence the payload split (§3.3).
3. **A ZSET disappears when emptied.** Free lifecycle, but it creates the §5 race.
4. **Scores are float64.** Exact for integers below 2^53, so Unix seconds are safe.
5. **`TxPipeline` is not a transaction.** No rollback.
6. **Pub/Sub drops messages.** Never the system of record.
7. **One PubSub connection per instance.** Per-user subscription exhausts `maxclients`.
8. **`IndexFromString` does not validate.** Always follow with `IsValid`.
9. **`GridDisk` returns a filled disk, not a ring.** Difference successive disks.
10. **Latitude comes first** in `NewLatLng`.
11. **Redis is single-threaded.** A slow Lua script blocks every client.
12. **Always set a TTL on a lock.** Otherwise a crash holds it forever.
