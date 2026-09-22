# matchmaking

Two binaries, one Go module:

- `cmd/pooling` — Spatial Pooling Service. HTTP + SSE ingestion.
- `cmd/engine`  — Matching Engine. Background worker pool.

They deploy independently and share only Redis. They live in one module
because they share Redis key formats, the queue payload struct, and the Lua
scripts — in separate modules that coupling would drift silently.

See `docs/01_SPATIAL_POOLING_SERVICE_DESIGN.md` for the full design, `docs/04_MATCHMAKING_DESIGN_FROZEN_V1.md`
for the binding spec, and `CLAUDE.md` for the invariants.

## Build

    go build -o bin/pooling ./cmd/pooling
    go build -o bin/engine  ./cmd/engine

## Test

    go test ./... -v

Tests that need Redis skip themselves unless `REDIS_ADDR` is set:

    REDIS_ADDR=localhost:6379 go test ./... -race

## Local Redis

No AOF: everything in Redis is reconstructible.

    docker run -d --name blind-redis -p 6379:6379 redis:7-alpine

Already created once? Start it again rather than recreating:

    docker start blind-redis

## Local JWT keypair

`keys/` is gitignored, so generate your own. Pooling verifies RS256 tokens with
the **public** key only — it must never hold a private key.

    mkdir -p keys
    openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out keys/jwt_private.pem
    openssl rsa -pubout -in keys/jwt_private.pem -out keys/jwt_public.pem

**Development only.** The private key exists locally purely so you can mint test
tokens. In production the Auth Service holds it and nothing else ever sees it —
see `../docs/AUTH_SERVICE_OVERVIEW.md`. 2048 bits is the minimum `LoadPublicKey`
accepts; 4096 is ~9x slower to verify for no benefit here.

When the Auth Service exists it will serve a JWKS endpoint and
`JWT_PUBLIC_KEY_PATH` gets replaced by a cached fetch.

## Configuration

Copy `.env.example` to `.env`. Every value is validated at boot — a bad config
fails the deploy visibly rather than starting healthy and erroring on every
request.

## Status

| Package | State |
|---|---|
| `internal/config` | done |
| `internal/models` | done |
| `internal/spatial` | done |
| `internal/store` | done |
| `internal/obs` | done |
| `internal/auth` | done |
| `internal/events` | done — interface + no-op; real Kafka producer pending |
| `internal/pool` | done — registry, stream, service, handler |
| `internal/reaper` | done |
| `cmd/pooling` | in progress |
| `internal/scoring` | not started |
| `internal/engine` | not started |
| `cmd/engine` | not started |

Work in the order given in `docs/TASKS.md`. It is dependency-ordered.
