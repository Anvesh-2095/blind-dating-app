# TASKS.md — Matchmaking Implementation Plan

Dependency-ordered. **Do one task per session. Stop at the boundary.**

Each task states: what it owns, what it must not touch, which design sections govern it, and the check that proves it done.

Read `../CLAUDE.md` first (module root).

---

## Progress

- [x] **T—** `internal/config`, `internal/models`, `internal/spatial`, `internal/store`
- [x] **T0** Verify the spatial ring test *(blocking)* — green 2026-09-12
- [x] **T1** `internal/obs` — logging and metrics — done 2026-09-22, 10 tests green
- [x] **T2** `internal/auth` — RS256 middleware — done 2026-09-22, 24 tests green
- [x] **T3** `internal/events` — Kafka interface + no-op — done 2026-09-22, 5 tests green
- [x] **T4** `internal/pool/registry.go` — in-process SSE routing — done 2026-09-22, 6 tests green against live Redis (`REDIS_ADDR=localhost:6379 go test ./internal/pool -race`). **Measured: 100 users → 1 Redis connection.**
- [x] **T5** `internal/pool/stream.go` — SSE writer — done 2026-09-22, 9 tests green (no Redis needed)
- [x] **T6** `internal/pool/service.go` — join / re-attach / leave / overnight / status — done 2026-09-22, 12 tests green. Surfaced two design gaps, both resolved and written into 04's amendment log: overnight now carries the **res-7** hex (§14.1), and a new **`matched:{user_id}`** key makes `/pool/status` able to report "matched" (§5 step 8).
- [x] **T7** `internal/pool/handler.go` — HTTP binding — done 2026-09-22, 30 tests green in `internal/pool`. Adds `pool.Readiness` for the drain flag (T9 calls `StartDraining()` on SIGTERM, **before** the drain sleep).
- [x] **T8** `internal/reaper` — ghost sweep — done 2026-09-22, 5 tests green. Adds `REAPER_INTERVAL` config, plus `store.ActiveHexes`/`QueueMembers`/`DeadUsers` (MGET-batched, one round trip per hex).
- [x] **T9** `cmd/pooling/main.go` — wiring, routes, drain — done 2026-09-22. Binary starts, serves, verified manually end-to-end (join → SSE `queued` → disconnect leaves the user queued). Adds `LOG_LEVEL` config. 4 drain-ordering tests.
      **Windows note:** `kill -TERM` from MSYS terminates the process instead of delivering a signal Go can observe, so the drain cannot be exercised end-to-end here — it works normally in a Linux container. `cmd/pooling/main_test.go` drives `drain()` directly so the ordering is verified on every platform.
- [ ] **T10** Pooling integration test against live Redis
- [x] **T11** `internal/scoring` — cosine, weights, penalty, greedy — done 2026-09-24, 79 assertions green, no Redis needed. Canonical 04 §6.3 worked example passes (X taken, Z excluded).
- [x] **T12** `internal/engine` — gather, worker, commit — done 2026-10-01, 8 unit tests green. `GatherParams` struct instead of 8 positional args (maxK/attemptsPerK are both int and adjacent — transposing them compiles and silently breaks the ladder).
- [x] **T13** `cmd/engine/main.go` — done 2026-10-01. Adds `CATEGORY_WEIGHTS` (closes old Q4) and `ENGINE_WORKERS` config. **Verified end-to-end with pooling:** two users joined, engine matched them at attempt 2, both received the same `session_id` over SSE.
- [x] **T14** Engine integration test — done 2026-10-01, all 10 scenarios green. Scenario 7 runs 8 concurrent workers on one pair: exactly 1 commits, 7 get `ErrClaimLost`.
- [x] **T15** Dockerfiles + compose — done 2026-10-01. `debian:bookworm-slim` runtime (not distroless: no shell means no `HEALTHCHECK`), cgo on, non-root, `.dockerignore` excludes `keys/`.

---

# T0 — Verify the spatial ring test

**Blocking. Do this before any new code.**

`internal/spatial/h3_test.go` exists but has never been run. If `Rings()` returns filled disks instead of exact rings, the distance penalty applies the wrong value to **every candidate** — with no error, just quietly worse matches.

```bash
go test ./internal/spatial -v
```

**Expected:** `TestRingSizes` passes with ring sizes 1, 6, 12 at k=0,1,2.

**If it fails with 1, 7, 19** → the differencing in `Rings()` is broken. Fix `Rings()`, not the test.

**If it fails to compile** → h3-go signature variance. Check `go doc github.com/uber/h3-go/v4 LatLngToCell`; adjust error handling **only in `h3.go`**.

Also record, for the record: the grid distance between Guwahati (26.1445, 91.7362) and a point ~2 km north (26.1620, 91.7362). Should be 1 or 2. This is the first real evidence about whether resolution 7's reach matches the §7 ladder's assumptions.

**Done when:** `go test ./internal/spatial -v` is fully green.

---

# T1 — `internal/obs`

**Owns:** logger construction and Prometheus collectors.
**Must not:** contain business logic, or import `pool`/`engine`/`store`.

## Files

`internal/obs/log.go`

```go
func NewLogger(level string) *slog.Logger
func WithRequestID(ctx context.Context, requestID string) context.Context
func FromContext(ctx context.Context) *slog.Logger
```

JSON handler to stdout. `WithRequestID` stores a logger carrying `request_id` so every line in a request path is correlatable across pooling → engine → session.

`internal/obs/metrics.go`

Register the collectors below. Names are `mm_` prefixed. Only define them here; other packages import and call.

| Metric | Type | Labels |
|---|---|---|
| `mm_queue_depth` | Histogram | — |
| `mm_wait_to_match_seconds` | Histogram | — |
| `mm_matches_total` | Counter | `k`, `attempt` |
| `mm_score_raw` / `mm_score_effective` | Histogram | `ring` |
| `mm_prompt_reached_total` | Counter | — |
| `mm_prompt_choice_total` | Counter | `choice` |
| `mm_sse_connections` | Gauge | — |
| `mm_reattach_total` | Counter | — |
| `mm_claim_contention_total` | Counter | — |
| `mm_lease_expired_total` | Counter | — |
| `mm_redis_command_seconds` | Histogram | `command` |

**Design:** 04 §12.

**Done when:** `go build ./internal/obs` passes and a scratch main prints a JSON log line with a `request_id` field.

---

# T2 — `internal/auth`

**Owns:** RS256 verification and the Gin middleware.
**Must not:** know anything about queues, Redis, or matching.

## File

`internal/auth/jwt.go`

```go
func LoadPublicKey(path string) (*rsa.PublicKey, error)
func Middleware(pub *rsa.PublicKey) gin.HandlerFunc
func UserID(c *gin.Context) (string, bool)
```

## Rules

- **RS256 only.** Reject any token whose header declares a different algorithm — including `none`, and including `HS256`, which is the classic algorithm-confusion attack when a verifier accepts both.
- Verify signature → check `exp` → require non-empty `sub`.
- Store `sub` in the Gin context under a package-private key type (not a bare string, to avoid collisions).
- On any failure: `401`, abort, no detail in the body about *why*.

**Invariant 2:** `user_id` comes from `sub` and nowhere else. `models.JoinRequest` has no `user_id` field — keep it that way.

**Design:** 04 §4.2.

## Test

`internal/auth/jwt_test.go` — generate a keypair in the test, then cover: valid token passes; expired rejected; wrong-key signature rejected; `alg: none` rejected; HS256-signed-with-public-key-as-secret rejected; missing `sub` rejected.

**Done when:** all six cases pass.

---

# T3 — `internal/events`

**Owns:** the event-publishing interface and a no-op implementation.
**Must not:** bring in a real Kafka client yet.

## File

`internal/events/producer.go`

```go
type Producer interface {
    Publish(ctx context.Context, topic string, key string, value any) error
    Close() error
}

func NewNoop(logger *slog.Logger) Producer
```

The no-op logs what it would have published and returns nil. This lets pooling and the engine be developed and tested without running a broker.

Define the event payloads here too:

```go
type SessionCreated struct {
    SessionID      string  `json:"session_id"`
    UserA          string  `json:"user_a"`
    UserB          string  `json:"user_b"`
    CreatedAt      int64   `json:"created_at"`
    RawScore       float64 `json:"raw_score"`
    EffectiveScore float64 `json:"effective_score"`
    Ring           int     `json:"ring"`
    Attempt        int     `json:"attempt"`
    RequestIDA     string  `json:"request_id_a"`
    RequestIDB     string  `json:"request_id_b"`
}

type OvernightEnrolled struct {
    UserID     string `json:"user_id"`
    H3Res5     string `json:"h3_res5"`
    EnrolledAt int64  `json:"enrolled_at"`
}
```

`SessionCreated` carries **both** raw and effective score — tuning the distance penalty later requires knowing the unpenalized value (04 §5 step 8).

Topic constants: `session-created`, `overnight-enrolled`.

**Design:** 04 §5 step 8, §14.

**Done when:** `go build ./internal/events` passes.

---

# T4 — `internal/pool/registry.go`

**Owns:** the in-process map from user ID to their SSE delivery channel, and the single shared `PubSub` fan-out loop.
**Must not:** write SSE bytes (that is T5) or touch business rules (T6).

This is the piece that makes **invariant 5** work.

## Design

```go
type Registry struct {
    mu    sync.RWMutex
    chans map[string]chan models.Notification
    ps    *redis.PubSub
    log   *slog.Logger
}

func NewRegistry(ctx context.Context, rdb *redis.Client, log *slog.Logger) *Registry
func (r *Registry) Add(ctx context.Context, userID string) (<-chan models.Notification, error)
func (r *Registry) Remove(ctx context.Context, userID string)
func (r *Registry) Run(ctx context.Context)   // fan-out loop
func (r *Registry) Count() int                 // for mm_sse_connections
func (r *Registry) Close() error
```

## Rules

- **One `rdb.Subscribe(ctx)` for the whole instance**, created in `NewRegistry`. `Add` calls `ps.Subscribe(ctx, store.NotifyChannel(userID))`; `Remove` calls `ps.Unsubscribe`.
- `Run` reads `ps.Channel()`, unmarshals into `models.Notification`, looks up the user's channel under `RLock`, and delivers.
- **Per-user channels are buffered (size 1) and send is non-blocking.** If the buffer is full, drop and log. A stalled SSE writer must never block the fan-out loop for every other user on the instance.
- Deriving the user ID: use the Redis channel name from the message, stripping the `notify:` prefix. Do not trust a user ID inside the payload.
- `Remove` must close the channel exactly once. Guard against double-remove (leave followed by disconnect).

**Design:** 04 §5.1.

## Test

`registry_test.go` against a live Redis (skip if `REDIS_ADDR` unset): add a user, `PUBLISH` to their channel, assert delivery; remove, publish again, assert no delivery; add 100 users and assert `rdb.Info("clients")` shows connections did not grow by 100.

**Done when:** those three pass, including the connection-count assertion — that is the invariant this task exists for.

---

# T5 — `internal/pool/stream.go`

**Owns:** SSE framing, the ping ticker, and the per-connection write loop.
**Must not:** decide *what* to send, or touch Redis.

## Design

```go
type Stream struct { ... }

func NewStream(c *gin.Context, pingInterval time.Duration) *Stream
func (s *Stream) Send(event string, data any) error
func (s *Stream) Run(ctx context.Context, notifications <-chan models.Notification, onEvent func(models.Notification) (stop bool)) error
```

## Rules

- Headers: `Content-Type: text/event-stream`, `Cache-Control: no-cache`, `Connection: keep-alive`, `X-Accel-Buffering: no` (the last stops nginx buffering the stream into uselessness).
- Frame format is exactly:
  ```
  event: match\n
  data: {"session_id":"..."}\n
  \n
  ```
  The trailing blank line terminates the event. Omitting it means the client never sees it.
- **Flush after every write.** Without a flush the event sits in Go's buffer. Use `c.Writer.Flush()`.
- Ping every `cfg.SSEPing` — SSE has no protocol keepalive and proxies reap idle connections (04 §4.6).
- Return when: the notification handler signals stop, `ctx` is cancelled, or `c.Request.Context()` is done (client disconnected).
- **A write error means the client is gone.** Return it; do not retry.

**Design:** 04 §4.6.

**Done when:** `go build ./internal/pool` passes. Behaviour is verified in T10.

---

# T6 — `internal/pool/service.go`

**Owns:** the join sequence, re-attach, leave, overnight enrollment, and status. The choreography.
**Must not:** know about HTTP status codes, Gin, or SSE framing.

This is the core of the service. Read 04 §4.4 fully before starting.

## Design

```go
type Service struct {
    store    *store.Store
    indexer  *spatial.Indexer
    registry *Registry
    events   events.Producer
    cfg      *config.Config
    log      *slog.Logger
}

type JoinResult struct {
    Hex          string
    JoinedAt     int64
    Reattached   bool
    Notifications <-chan models.Notification
}

func (s *Service) Join(ctx context.Context, userID string, req *models.JoinRequest) (*JoinResult, error)
func (s *Service) Leave(ctx context.Context, userID string) error
func (s *Service) Heartbeat(ctx context.Context, userID string) error
func (s *Service) Overnight(ctx context.Context, userID string) error
func (s *Service) Status(ctx context.Context, userID string) (*models.StatusResponse, error)
```

## Join, exactly

1. `spatial.ValidateCoords` → on failure return `ErrBadCoords` (handler maps to 422).
2. `store.AcquireJoinLock(userID, cfg.JoinLockTTL)`.
   - **true** → fresh join, continue at 3.
   - **false** → **re-attach**. Read the hex from `store.GetPayload`, then `store.JoinedAt(userID, hex)` for the original score. If either is missing → `ErrInconsistentState` (handler maps to 409). Set `Reattached: true`, skip to step 7. **Do not `ZADD` again. Do not call `Now()`.**
3. `indexer.CellFor(lat, lng)`.
4. `store.Now(ctx)` — Redis clock, invariant 1.
5. `req.ToPayload(userID, hex, joinedAt)` then `store.Enqueue(payload, cfg.PayloadTTL)`.
6. `store.RegisterHex(hex, now)` — uses `ZADD NX`, invariant 17.
7. `store.Heartbeat(userID, cfg.HeartbeatTTL)`.
8. `registry.Add(userID)` → return the channel.

**On any error after step 2 in a fresh join, release the join lock** before returning, or the user is locked out for 15 minutes by a transient failure.

## Leave

`store.Dequeue(userID, hex)` + `store.ClearUserState(userID)` + `registry.Remove(userID)`. Idempotent. Needs the hex, so read the payload first; if it is gone, still clear state.

## Overnight

1. `store.IsPrompted(userID)` → false means `ErrNotPrompted` (handler maps to 409). The prompt has not fired; enrolling now would skip the live search (invariant, 04 §4.1).
2. Read the payload for coordinates... **and here is a problem you must surface, not work around:** the payload does not carry lat/lng (they were stripped, 04 §3.3), but overnight enrollment needs a **resolution 5** cell. The res-7 hex cannot be converted to res 5 reliably — H3 parents do not cleanly contain children (04 §1.1).

   **Do not invent a solution.** Report it. The likely fix is that `/overnight` takes lat/lng in its request body, but that is a design change and needs a decision.
3. Emit `events.OvernightEnrolled`.
4. `Leave`.

## Status

Read payload + `ZSCORE`. Compute `attempt = floor((now − joined_at) / cfg.BatchTick) + 1`. Include `prompted`.

## Errors

Define sentinels: `ErrBadCoords`, `ErrInconsistentState`, `ErrNotPrompted`, `ErrNotQueued`. The handler maps these to status codes; the service never names a status code.

**Design:** 04 §4.4, §4.9, §14.

## Test

`service_test.go` against live Redis: fresh join creates all expected keys; second join re-attaches with the **same** `joined_at`; leave clears everything; overnight without `prompted` returns `ErrNotPrompted`; bad coordinates return `ErrBadCoords`.

**Done when:** those pass, **and the §14 lat/lng gap has been reported rather than patched over.**

---

# T7 — `internal/pool/handler.go`

**Owns:** binding, status-code mapping, and wiring a stream to a service call.
**Must not:** call Redis directly or contain business rules.

## Design

```go
func RegisterRoutes(r *gin.Engine, svc *Service, pub *rsa.PublicKey, cfg *config.Config)
```

| Route | Handler behaviour |
|---|---|
| `POST /api/v1/pool/join` | Bind, call `svc.Join`, open the stream, send `queued`, run the loop |
| `POST /api/v1/pool/heartbeat` | `svc.Heartbeat` → 204 |
| `POST /api/v1/pool/overnight` | `svc.Overnight` → 204 |
| `DELETE /api/v1/pool/leave` | `svc.Leave` → 204 |
| `GET /api/v1/pool/status` | `svc.Status` → 200 JSON |
| `GET /healthz` | 200 always |
| `GET /readyz` | 200, or 503 once draining |
| `GET /metrics` | Prometheus handler |

Auth middleware on the `/api/v1` group only.

## Error mapping

| Service error | HTTP |
|---|---|
| bind failure | 400 |
| `ErrBadCoords` | 422 |
| `ErrInconsistentState` | 409 |
| `ErrNotPrompted` | 409 |
| `ErrNotQueued` | 404 |
| Redis unreachable | 503 |
| anything else | 500 |

422 is deliberately distinct from 400 — a malformed body is a client bug, out-of-range coordinates are a data bug (04 §4.5).

## The join handler, specifically

1. `c.ShouldBindJSON(&req)` → 400 on failure.
2. `auth.UserID(c)` → 401 if absent.
3. `svc.Join(...)` → map errors.
4. `NewStream(c, cfg.SSEPing)`, send `models.EventQueued` with hex and `joinedAt`.
5. `stream.Run(...)` with a handler that, per notification type:
   - **MATCH** → send `match`, `store.MarkDelivered(sessionID, cfg.DeliveredTTL)`, `svc.Leave`, return `stop = true`
   - **EXHAUSTED** → send `exhausted` with `{"options":["overnight","exit"]}`, return `stop = false` (connection stays open, 04 §7)
6. On return, `registry.Remove`. **Do not dequeue** — invariant 7 requires letting `hb` lapse instead.

**Design:** 04 §4.1, §4.5, §4.6, §5.3.

**Done when:** `go build ./...` passes. Behaviour verified in T10.

---

# T8 — `internal/reaper`

**Owns:** the periodic sweep for queue entries whose heartbeat has expired.

```go
type Reaper struct { ... }
func New(store *store.Store, cfg *config.Config, log *slog.Logger) *Reaper
func (r *Reaper) Run(ctx context.Context)
```

Every `cfg.ReaperInterval`: read `mm:work` for active hexes; for each, `ZRANGE` the members; for each member check `store.IsAlive`; remove the dead.

**Efficiency:** batch the liveness checks with a pipeline rather than one `EXISTS` per user. A dense hex means 500 round trips otherwise.

**Do not** remove a user whose heartbeat is alive but whose connection dropped — that is the reconnect window (invariant 7).

Respect `ctx` cancellation so shutdown is clean.

**Design:** 04 §4.10.

**Done when:** a test with a live Redis shows a user with an expired `hb` is removed and one with a live `hb` is not.

---

# T9 — `cmd/pooling/main.go`

**Owns:** construction, wiring, and lifecycle. **No logic whatsoever.**

## Sequence

1. `config.Load()` → on error, log and `os.Exit(1)`. Fail visibly at boot (04 §11).
2. `obs.NewLogger`.
3. `store.New` → exits if Redis is unreachable.
4. `spatial.NewIndexer(cfg.H3Resolution)`.
5. `auth.LoadPublicKey(cfg.JWTPublicKeyPath)`.
6. `events.NewNoop`.
7. `pool.NewRegistry`, then `go registry.Run(ctx)`.
8. `pool.NewService`.
9. Gin engine, `pool.RegisterRoutes`.
10. `go reaper.Run(ctx)`.
11. `http.Server` with the Gin handler; `go srv.ListenAndServe()`.
12. Wait on `SIGTERM` / `SIGINT`.

## Shutdown — invariant 7, get this right

```
signal received
  → set draining = true      (readyz now returns 503; LB stops sending new joins)
  → sleep cfg.ShutdownDrain  (default 60s; held streams keep running)
  → cancel the root context  (fan-out loop and reaper stop)
  → srv.Shutdown(timeout)
  → store.Close(), registry.Close()
```

The drain window is what stops a rolling deploy from dropping every searcher mid-search (04 §2.2). Readiness must fail **before** the sleep, not after.

**Done when:** the binary starts, serves `/healthz`, and on `SIGTERM` logs the drain, waits, and exits cleanly.

---

# T10 — Pooling integration test

**Owns:** end-to-end verification against a live Redis.

`internal/pool/integration_test.go`, skipped when `REDIS_ADDR` is unset.

| # | Scenario | Assertion |
|---|---|---|
| 1 | Join | `queue:h3:7:{hex}`, `payload:`, `searching:`, `hb:`, `mm:work` all created; `queued` event received |
| 2 | Re-attach | Second join returns the **same** `joined_at`; `ZCARD` is still 1 |
| 3 | Match delivery | `PUBLISH notify:{user}` a MATCH → client receives `match`, `delivered:` set, `searching:` cleared |
| 4 | Exhausted | Publish EXHAUSTED → client receives it, **connection stays open**, user still queued |
| 5 | Leave | All keys cleared, `ZCARD` 0, ZSET auto-deleted |
| 6 | Disconnect | Close the client. Assert user is **still queued** and `hb:` still exists — invariant 7 |
| 7 | Ping | With `SSE_PING=1s`, at least two `ping` events inside 3s |
| 8 | Bad coords | lat 91 → 422 |
| 9 | Overnight ungated | Without `prompted:` → 409 |
| 10 | Connection count | 100 concurrent joins do not add 100 Redis connections — invariant 5 |

Scenarios 6 and 10 are the ones that catch regressions of the two subtlest invariants. Do not skip them.

**Done when:** all ten pass against a live Redis.

---

# T11 — `internal/scoring`

**Owns:** all vector math and pair selection. Pure functions, no I/O.
**Must not:** touch Redis, Gin, or config parsing.

## Files

`cosine.go`

```go
func Cosine(a, b []float64) float64
```

Return 0 for nil, empty, length-mismatched, or zero-magnitude inputs — never NaN, never panic. A NaN escaping into the score matrix silently poisons the sort.

`weights.go`

```go
type Weights map[string]float64
func ParseWeights(s string) (Weights, error)   // "music:0.15,books:0.10,..."
func Score(a, b models.Vectors, w Weights) (float64, bool)
```

Implements dynamic weight normalization (04 §6.2):

```
           Σ  I_k · w_k · Cosine(V_k^A, V_k^B)
Score  =  ─────────────────────────────────────
           Σ  I_k · w_k
```

`I_k = 1` iff **both** users have data for category k. If the denominator is 0 → return `(0, false)`: no shared categories means **ineligible**, not zero score. Never divide by zero.

**Chat style is dual-sided** and special-cased:

```
S_chat = ½ [ Cosine(chat_own^A, chat_pref^B) + Cosine(chat_own^B, chat_pref^A) ]
```

It uses the weight keyed `chat_style` but reads `chat_own` and `chat_pref`.

`ParseWeights` must reject a set that does not sum to 1.0 (within float tolerance).

`penalty.go`

```go
func Effective(raw float64, ring int, penalties []float64) float64
```

`effective = raw − penalties[ring]`. Clamp the ring index defensively.

`greedy.go`

```go
type Candidate struct {
    Payload *models.QueuePayload
    Ring    int
    K       int          // this user's permitted ring, from wait time
}

type Pair struct {
    A, B                *models.QueuePayload
    RawScore            float64
    EffectiveScore      float64
    Ring                int
}

func Solve(centre []Candidate, ring []Candidate, w Weights, penalties []float64, floor float64) []Pair
```

1. Build all eligible pairs. Eligibility: gender/target, mutual age range, neither in the other's `seen`, and the **symmetry rule** — `gridDistance(A,B) <= min(A.K, B.K)` (04 §7).
2. Score each, apply the penalty, drop any below `floor`.
3. Sort by **effective** score descending.
4. Walk; take a pair if both are unclaimed; mark claimed.
5. Only users whose home hex is the centre may be claimed — **centre-hex-owns-the-claim**, invariant 11.

**Design:** 04 §6 entire, §7.

## Test

Table-driven, no Redis needed:

- Cosine: identical vectors → 1.0; orthogonal → 0; zero vector → 0 not NaN; mismatched lengths → 0.
- Weights: missing category drops out of both numerator and denominator; two of five categories present → divisor 0.5 and those two normalize to 100%; no shared categories → `(0, false)`.
- Dual-sided chat style computes both directions.
- Penalty: k=1 subtracts exactly 0.05.
- Greedy: the §6.3 worked example — X(k=1, raw 0.70), Y(k=0, raw 0.62), Z(k=1, raw 0.63) at floor 0.60 → **X is taken, Z is excluded**.
- Symmetry: a k=2 user and a k=0 user two rings apart do **not** pair.

**Done when:** all pass, especially the worked example — it is the canonical check that penalty and floor interact correctly.

---

# T12 — `internal/engine`

**Owns:** the tick loop. Read 04 §5 fully first.

## Files

`gather.go`

```go
func Gather(ctx context.Context, st *store.Store, ix *spatial.Indexer, hex string, maxK int, cap int64, tick time.Duration, now int64) ([]scoring.Candidate, []scoring.Candidate, error)
```

- `ix.Rings(hex, maxK)` → cells grouped by ring.
- For each cell: `st.OldestN(cell, cap)` then `st.GetPayloads(ids)`.
- **Attach the ring index to every candidate.** The penalty is indexed by ring, so flattening loses it (invariant 10).
- Compute each candidate's own `K` from their wait: `attempt = floor((now − joined_at)/tick)+1`, then `k = (attempt−1) / attemptsPerK`, capped at `maxK`.
- Return centre candidates and ring candidates separately — only centre users may be claimed.

`worker.go`

```go
func (w *Worker) Run(ctx context.Context)
func (w *Worker) tick(ctx context.Context) error
```

Per tick: `st.Now()` → `st.LeaseHex(now, cfg.WorkLeaseTTL)` → on `ErrNoWork` sleep briefly and return → `Gather` → determine the floor from the **oldest** centre candidate's attempt → `scoring.Solve` → `Commit` each pair → `st.FinishHex(hex, now + tick)`.

**Also per tick:** for every candidate evaluated at `k == maxK`, `st.MarkMaxKSeen`. And for every unmatched centre candidate with `attempt > maxAttempts` **and** `HasMaxKSeen` true, `st.MarkPrompted` — publishing `EXHAUSTED` only if `MarkPrompted` returns true (04 §5.1).

`commit.go`

```go
func Commit(ctx context.Context, st *store.Store, ev events.Producer, workerID string, p scoring.Pair, cfg *config.Config) error
```

1. `st.Claim(A, workerID, cfg.ClaimTTL)` → false means skip.
2. `st.Claim(B, ...)` → false means `st.ReleaseClaim(A)` and skip. **Releasing A matters** — otherwise A is locked out for the full TTL over a pairing that never happened.
3. Generate a session ID.
4. `st.Dequeue` both; `st.ClearUserState` both.
5. `ev.Publish("session-created", ...)` with **both** raw and effective scores.
6. `PUBLISH notify:{A}` and `notify:{B}`.

**Do not delete claims on success** — they expire. Deleting one could release a claim another worker is acting on.

**Design:** 04 §5 entire.

**Done when:** `go build ./internal/engine` passes and unit tests for attempt/k derivation pass.

---

# T13 — `cmd/engine/main.go`

Same shape as T9. Config → logger → store → indexer → weights → events → spawn N workers → wait for signal → cancel → wait for workers with a timeout.

Worker count from config, default `runtime.NumCPU()`.

Each worker needs a unique `workerID` (hostname + index) for claim attribution.

No drain window needed — the engine holds no client connections. Cancelling mid-tick is safe: leases expire and another worker picks the hex up.

**Done when:** the binary starts, logs lease attempts, and exits cleanly on SIGTERM.

---

# T14 — Engine integration test

Against live Redis, skipped when `REDIS_ADDR` is unset.

| # | Scenario | Assertion |
|---|---|---|
| 1 | Two compatible users, same hex | Pair forms, both dequeued, `session-created` emitted |
| 2 | Two incompatible (gender) | No pair; both still queued |
| 3 | Seen-list | A has B in `seen` → no pair |
| 4 | Floor | Low-similarity pair at attempt 1 (floor 0.75) does not form; at attempt 6 (0.35) it does |
| 5 | Ring penalty | Same-hex 0.62 beats adjacent-hex 0.63 |
| 6 | Symmetry | k=2 user and fresh k=0 user two rings apart do not pair |
| 7 | Claim contention | Two workers on the same hex produce exactly one pair |
| 8 | Empty queue | Hex deregistered from `mm:work` |
| 9 | Lease | A leased hex is not re-leased before expiry |
| 10 | Exhaustion | After 6 attempts with no match, `prompted:` set and `EXHAUSTED` published **once** |

Scenario 10 must assert **once**, not at-least-once — the idempotency guard is the point (04 §5.1).

**Done when:** all ten pass.

---

# T15 — Deployment

`deploy/pooling.Dockerfile`, `deploy/engine.Dockerfile` — multi-stage, cgo enabled (h3-go), non-root user, healthcheck hitting `/healthz`.

Note: cgo means you cannot use `CGO_ENABLED=0` with a scratch base. Use `gcr.io/distroless/base` or `alpine` with the right libc.

`deploy/docker-compose.yml` — redis, pooling, engine, with the pooling service depending on redis health.

**Done when:** `docker compose up` brings up all three and `curl localhost:8080/healthz` returns 200.

---

# Known open items

Carry these forward; do not resolve them unilaterally.

| # | Item | Surfaces in |
|---|---|---|
| 1 | ~~`/overnight` needs lat/lng for a res-5 cell~~ **RESOLVED 2026-09-22:** the event carries the **res-7 hex** instead. Pooling already has it, no contract change, and it avoids reintroducing the parent-containment geometry that ruled out roll-up. `overnight_queue.h3_res5` → `h3_res7`; the batch expands k-rings. See 04 §14.1. | T6 ✓ |
| 1b | **`GET /pool/status` could never report "matched"** — commit clears the queue entry, so a matched user read as `not_found` with no session id, contradicting 04 §5.1's justification for fire-and-forget Pub/Sub. **RESOLVED 2026-09-22:** new `matched:{user_id}` key, written by the engine at commit before it clears state. **T12 must write it.** | T6 ✓ / T12 |
| 2 | Base weights `w_k` per category — owned by profile creation | T11 |
| 3 | Vector dimensionality — constrained to 64–128 dims, enforced upstream | — |
| 4 | Real Kafka producer replacing the no-op | T3 |
| 5 | Overnight batch itself — separate service, interface decided in 04 §14 | — |
| 6 | Every number in the §7 ladder is an unvalidated guess | after T14 |

---

# Definition of done for v1

- [ ] `go build ./...` clean
- [ ] `go test ./... -v` green, including both integration suites
- [ ] Both binaries start, serve, and shut down cleanly
- [ ] A user can join, be matched, and receive the result over SSE
- [ ] All 18 invariants in `../CLAUDE.md` hold, with the tests that prove each
- [ ] `/metrics` exposes the §12 collectors
- [ ] No hardcoded numeric values outside `config`
