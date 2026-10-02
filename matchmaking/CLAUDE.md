# CLAUDE.md — Matchmaking Module

Operating context for agents working in `blind-dating-app/matchmaking/`.

**Read this file fully. Read design sections on demand — do not load the whole design doc.**

---

## What this module is

Two Go binaries, one module. Part of a blind dating app where strangers are matched on trait vectors and chat anonymously before revealing profiles.

| Binary | Role | Scales on |
|---|---|---|
| `cmd/pooling` | HTTP + SSE ingestion. GPS → H3 cell → Redis queue. Holds the client stream. | concurrent connections |
| `cmd/engine` | Background workers. Lease a hex, score pairs, claim, commit. | CPU |

They share Redis and nothing else. Separate deployables, one module — because they share key formats, the payload struct, and Lua scripts, and in separate modules that coupling drifts **silently**.

Module path: `github.com/Anvesh-2095/blind-dating-app/matchmaking`

---

## Invariants — never violate these

Each was decided deliberately. If a change appears to require breaking one, **stop and ask** rather than working around it. Most failures here are silent.

| # | Invariant | What breaks otherwise |
|---|---|---|
| 1 | ZSET scores come from **Redis `TIME`**, never `time.Now()` | Instance clock drift breaks oldest-first ordering *and* the attempt ladder. No error raised. |
| 2 | `user_id` comes from the JWT `sub` claim, **never the request body** | Any authenticated user can enqueue as anyone. Verification becomes theatre. |
| 3 | Pooling opens **no Postgres connection** | Breaks the zero-DB property the engine's speed depends on. |
| 4 | Score floors are **monotonically non-increasing** | "Nothing that qualified at attempt N is disqualified at N+1" silently stops holding. |
| 5 | One `PubSub` per instance; channels added/removed per user | Per-user `Subscribe()` allocates a dedicated TCP connection. 10k searchers exhausts `maxclients`. |
| 6 | ZSET member is `user_id`; payload lives in `payload:{user_id}` | `ZREM` addresses members by exact bytes; re-attach becomes an O(n) scan. |
| 7 | Connection drop does **not** dequeue — let `hb` TTL lapse | A rolling deploy silently dequeues every searcher mid-search. |
| 8 | `/join` is **idempotent**; a failed `SET NX` means re-attach, not 409 | A reconnect would reset queue position and restart the attempt ladder. |
| 9 | Attempt number is **derived** from the ZSET score, never stored | A counter double-increments on lease expiry and retry, which are normal events here. |
| 10 | Distance penalty is **per candidate, by ring**; floors stay monotone | A rising floor can only truncate a sorted list, never reorder it. |
| 11 | Centre hex owns the claim — only claim users whose home hex is the centre | Pairs get evaluated twice, from both centres. |
| 12 | Claims are atomic (single key); reads are not | Cross-hex atomic reads are impossible under Cluster and unnecessary. |
| 13 | Empty-queue check and `ZREM` are **one Lua script** | A concurrent join orphans that user forever. |
| 14 | Key braces are **placeholder notation** — never emit literal `{` `}` | In Redis Cluster `{...}` is hash-tag syntax and changes slot assignment. |
| 15 | Pooling treats vectors as **opaque** — never inspect or validate contents | Couples pooling to the profile schema for no benefit. |
| 15a | `models.Vectors` is `map[string][]float64`, **never a struct** | A struct makes every new category a coordinated two-binary redeploy; a skewed deploy order then silently zeroes that category for every user. The implementation drifted to a struct once already — see 04 amendments. |
| 16 | **Nothing numeric is hardcoded.** All config, validated at boot. | Every timing value in the design is an unvalidated guess and will move. |
| 17 | `ZADD NX` when registering a hex in `mm:work` | Without NX, every joiner pushes the poll time back and busy hexes never get processed. |

---

## Current status

| Package | State | Notes |
|---|---|---|
| `internal/config` | done | Env → struct, fail-fast validation |
| `internal/models` | done | `JoinRequest`, `QueuePayload`, `Vectors`, SSE events |
| `internal/spatial` | done, **verified** | H3 wrapper + tests. T0 green 2026-09-12: rings are 1/6/12, not filled disks |
| | | Measured reach at res 7 is shorter than 04 §7 claims — k=1 ≈ 2–3 km, k=2 ≈ 4–5 km, not 3–4 / 6. Decided to leave §7 as written and keep `MAX_K=2`; see `CLAUDE_CODE_CONTEXT.md` §8.2a. Do not tune the ladder off §7's reach column. |
| `internal/store` | done, untested | Compiles; never touched a live Redis |
| `internal/obs` | done | `NewLogger`/`WithRequestID`/`FromContext` + 12 `mm_` collectors + `Handler()`. 10 tests green |
| `internal/auth` | done | `LoadPublicKey`/`Middleware`/`UserID`. RS256 pinned twice; alg-confusion and `alg:none` covered by tests. 24 tests green. **Reference implementation for every other service** — see `docs/AUTH_SERVICE_OVERVIEW.md` |
| `internal/events` | done | `Producer` interface + no-op, `SessionCreated`/`OvernightEnrolled`, topic constants. 5 tests green. **`SessionCreated` carries `hex_a`/`hex_b` per 04 §5 step 8** — TASKS.md's struct omitted them |
| `internal/pool` | **done (T4–T7)** | `registry.go`: shared PubSub fan-out, **measured 100 users → 1 connection**. `stream.go`: SSE framing, ping, disconnect detection. `service.go`: join/re-attach/leave/heartbeat/overnight/status. `handler.go`: routes, status mapping, `Readiness` drain flag. 30 tests |
| | | **`Leave` dequeues; `Detach` does not.** A dropped connection calls Detach (invariant 7) — using Leave there would make a rolling deploy drop every searcher |
| | | **T12 MUST call `store.MarkMatched` at commit, before `ClearUserState`.** It is the only thing that survives commit, and `/pool/status` cannot report "matched" without it (04 §5 step 8) |
| `internal/reaper` | done | Sweeps `mm:work` → `QueueMembers` → `DeadUsers` (one MGET per hex). Reaps on **heartbeat expiry, never connection state** — a live `hb` with a dropped connection is the reconnect window. **Never deregisters an empty hex** — that is `FinishHex`'s Lua script, and doing it here reintroduces the empty-queue race. 5 tests |
| `cmd/pooling` | done | Wiring + lifecycle, no logic. Drain order: readiness FIRST, then hold streams, then cancel root ctx, then `srv.Shutdown`. 4 tests |
| `internal/scoring` | done | `Cosine` (never NaN), `ParseWeights`/`Score` (dynamic normalization, dual-sided chat style), `Effective`, `Solve` (greedy). 79 assertions, no Redis. Canonical 04 §6.3 example passes |
| | | **`Candidate.Ring` IS the grid distance** for centre↔ring pairs, so the symmetry rule needs no `GridDistance` call — that would be cgo, 250k times per hex |
| `internal/engine` | done | `gather.go` (centre/ring split, K from wait), `worker.go` (tick loop, maxk_seen, prompt gating), `commit.go` (claim both or neither). 8 unit + 10 integration tests |
| `cmd/engine` | done | Workers = `NumCPU` by default. **No drain window** — a cancelled worker's lease expires and another picks the hex up |

**Work in the order given in `TASKS.md`.** It is dependency-ordered. Do not skip ahead.

---

## Where to find design answers

All design docs live in `matchmaking/docs/`. Paths below are relative to that folder.

Do not load whole documents. Read the section you need.

| Question | Document · section |
|---|---|
| Exact Redis key formats, TTLs, example values | `04_MATCHMAKING_DESIGN_FROZEN_V1.md` §3 |
| Queue payload shape and field meanings | 04 §3.3 |
| Why payload is not the ZSET member | 04 §3.4 |
| Vector dimensionality constraint | 04 §3.5 |
| Redis durability model | 04 §3.2 |
| HTTP endpoints, status codes, SSE events | 04 §4.1, §4.5 |
| Authentication model | 04 §4.2 |
| Join sequence step by step | 04 §4.4 |
| SSE vs WebSocket reasoning | 04 §4.6 |
| Heartbeat mechanism | 04 §4.8 |
| Leave, ghost reaping, empty-queue race | 04 §4.9–4.11 |
| Engine loop, all 9 steps | 04 §5 |
| Lua scripts with full commentary | 04 §5 steps 1 and 9 |
| Notification path, PubSub model | 04 §5.1 |
| Attempt derivation and `maxk_seen` | 04 §5.1 |
| Push notifications, `delivered` marker | 04 §5.2–5.3 |
| Scoring formula, dynamic weights | 04 §6.2 |
| Distance penalty with worked example | 04 §6.3 |
| Greedy solver | 04 §6.4 |
| Timing ladder table, symmetry rule | 04 §7 |
| Session lifecycle, ghost thresholds | 04 §8 |
| Penalty table | 04 §9 |
| Full config list, validation rules | 04 §11 |
| Metrics to emit | 04 §12 |
| Overnight batch interface | 04 §14 |
| Every rejected alternative with reason | `01_SPATIAL_POOLING_SERVICE_DESIGN.md` §8 |
| Redis command reference and traps | `Redis_and_H3_Reference.md` |
| How the design evolved, reversals | `05_DESIGN_HISTORY.md` |
| Cross-service context, current blockers | `../../CLAUDE_CODE_CONTEXT.md` (repo root) |

**Before proposing an alternative approach, check 01 §8.** Thirty-three alternatives were considered and rejected with stated reasons. Re-proposing one wastes a turn.

---

## Conventions

**Errors.** Wrap with `%w` and context: `fmt.Errorf("enqueue %s: %w", userID, err)`. Never `panic` in library code. Never swallow an error silently.

**`redis.Nil` is not a failure.** A missing key returns the sentinel `redis.Nil`. Check it with `errors.Is` on every `GET`, `ZSCORE`, and script that can return nothing. Treating it as an error makes every cache miss look like an outage — the single most common go-redis bug.

**Context first.** `func (s *Store) Foo(ctx context.Context, ...)`. Always propagate; never `context.Background()` inside a request path.

**Doc comments explain *why*, not *what*.** The existing code is the reference. `// AcquireJoinLock attempts SET NX` is useless; the existing comment explaining that a false return means re-attach rather than an error is the standard.

**Tests are table-driven.** See `internal/spatial/h3_test.go`.

**Logging.** `log/slog`, JSON handler, `request_id` on every line in a request path.

**No new dependencies without asking.** Current set: gin, go-redis/v9, h3-go/v4, golang-jwt/v5, prometheus/client_golang.

---

## Gotchas that have already cost time

**h3-go signature variance.** Across v4 minor versions, `LatLngToCell`, `GridDisk`, and `GridDistance` either return `(T, error)` or just `T`. `internal/spatial/h3.go` is written for the error-returning form. If it does not compile, check with `go doc github.com/uber/h3-go/v4 LatLngToCell` and adjust **only in that file** — never by removing error handling elsewhere.

**h3-go is cgo.** Requires a 64-bit C toolchain. On Windows that means mingw-w64, not the abandoned 32-bit MinGW.org. Symptom of the wrong one: `cc1.exe: sorry, unimplemented: 64-bit mode not compiled in`.

**`GridDisk` returns a filled disk, not a ring.** k=0,1,2 gives 1, 7, 19 cells. `Rings()` differences successive disks to get 1, 6, 12. The distance penalty is indexed by ring, so flattening applies the wrong penalty to every candidate — silently.

**Gin's `required` means "not the zero value".** `"age": 0` is rejected as missing. For any field where zero is legitimate, use `*int`.

**Lua receives `ARGV` as strings.** Format int64 with `strconv.FormatInt`. A client emitting `1.7e9` makes `ZRANGEBYSCORE` match nothing, and hexes stay permanently un-leased with no error anywhere.

**IDEs strip imports.** `undefined: h3` at many line numbers with no error about the import itself means the import block was edited by the IDE. `go build` is the authority, not the editor.

**`TxPipeline` is not a transaction.** MULTI/EXEC means "consecutive, nothing interleaved" — there is no rollback.

**Sending on a closed channel panics, and a panic in a goroutine kills the PROCESS.** `recover()` only works in the goroutine that panicked, so a parent's `defer recover()` does not save you. In `pool.Registry` this would drop every held SSE stream on the instance, not just the one user's. The defence is that `Remove` closes under the write lock while `dispatch` sends under the read lock — mutually exclusive by construction. Verified: the same code with the close moved outside the lock panics within a few thousand rounds. Only safe because the send is non-blocking; holding a lock across a blocking send would deadlock the instance.

**Redis processes SUBSCRIBE asynchronously.** Publishing immediately after `Add` races and can deliver to nobody. Tests must wait on `PUBSUB NUMSUB` rather than assuming the subscription has landed.

**Windows cannot deliver SIGTERM.** `kill -TERM` from MSYS/git-bash terminates the process outright rather than handing Go an observable signal, so the SIGTERM drain cannot be tested end-to-end on this machine — it behaves normally in a Linux container. `cmd/pooling/main_test.go` drives `drain()` directly for that reason. Do not "fix" the signal handling based on Windows behaviour.

**A write to a disconnected client SUCCEEDS.** It lands in the kernel send buffer and only errors much later, if ever — so `Send` returning nil proves nothing about whether anyone is listening. `c.Request.Context().Done()` is the only reliable disconnect signal, and it is what makes "connection lifetime equals queue lifetime" true (04 §4.7).

**An SSE event without its trailing blank line never arrives.** The blank line terminates the frame; omit it and the client holds a half-read event forever, with no error on either side. Equally, every write must be flushed — Go buffers the response body, so an unflushed event sits in memory until the handler returns, which for a 90-second stream means the client sees nothing.

---

## Local environment

```bash
docker run -d --name blind-redis -p 6379:6379 redis:7-alpine
```

No AOF — everything in Redis is reconstructible (04 §3.2).

```bash
go build ./...
go test ./... -v
go build -o bin/pooling ./cmd/pooling
go build -o bin/engine  ./cmd/engine
```

Copy `.env.example` to `.env` for local values. Never commit `.env` or `keys/`.

---

## Working agreement

- **One task per session**, from `TASKS.md`, in order.
- **Stop at the task boundary.** Do not start the next one.
- **Do not create files outside the task's stated scope.**
- **Run the acceptance check** before declaring a task done.
- If the design is silent on something, **say so and ask** — do not invent a rule. The design is unusually complete; a gap is more likely a misread than an omission.
- If implementation reveals the design is *wrong* — this happened four times during design — **say so explicitly**, explain what breaks, and wait. Do not silently work around it.
