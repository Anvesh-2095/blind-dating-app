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

## Local Redis

No AOF: everything in Redis is reconstructible.

    docker run -d --name blind-redis -p 6379:6379 redis:7-alpine

## Status

| Package | State |
|---|---|
| `internal/config` | done |
| `internal/models` | done |
| `internal/spatial` | done |
| `internal/store` | done |
| `internal/auth` | not started |
| `internal/pool` | not started |
| `internal/reaper` | not started |
| `internal/obs` | not started |
| `internal/engine` | not started |
| `internal/scoring` | not started |
