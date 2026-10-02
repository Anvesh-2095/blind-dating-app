# Matching Engine.
#
# Build from the MODULE ROOT, not from deploy/:
#   docker build -f deploy/engine.Dockerfile -t blind/engine .
#
# Same shape as pooling.Dockerfile, two differences that matter: the engine
# holds no client connections, so it needs no drain window and can stop
# quickly; and it scales on CPU rather than on connection count.

# ---------- build ----------
FROM golang:1.26-bookworm AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO required for h3-go, so no scratch base. See pooling.Dockerfile.
ENV CGO_ENABLED=1
RUN go build -trimpath -ldflags="-s -w" -o /out/engine ./cmd/engine

# ---------- runtime ----------
FROM debian:bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*

RUN useradd --system --no-create-home --uid 10002 engine

COPY --from=build /out/engine /usr/local/bin/engine

USER 10002

# Metrics and liveness only — the engine serves no API. Clients never reach it.
EXPOSE 8081

HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
    CMD curl -fsS http://localhost:8081/healthz || exit 1

# No drain window needed, unlike pooling. A worker cancelled mid-tick leaves
# its hex leased, and that lease expires on its own WORK_LEASE_TTL so another
# instance picks the hex up — nothing is lost. The default stop timeout is
# fine here.
STOPSIGNAL SIGTERM

ENTRYPOINT ["/usr/local/bin/engine"]
