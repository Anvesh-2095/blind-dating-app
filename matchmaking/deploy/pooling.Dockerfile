# Spatial Pooling Service.
#
# Build from the MODULE ROOT, not from deploy/:
#   docker build -f deploy/pooling.Dockerfile -t blind/pooling .

# ---------- build ----------
FROM golang:1.26-bookworm AS build

WORKDIR /src

# Dependencies first, in their own layer. They change far less often than the
# source, so editing a .go file does not re-download the module cache.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO IS REQUIRED AND MUST STAY ON.
#
# h3-go is a cgo binding to Uber's C library, so CGO_ENABLED=0 does not build —
# and that is also why the runtime stage cannot be `scratch`: the binary links
# against the C runtime. bookworm here and bookworm-slim below means both
# stages share the same glibc. Mixing a glibc build with an Alpine (musl)
# runtime produces a binary that will not start.
ENV CGO_ENABLED=1
RUN go build -trimpath -ldflags="-s -w" -o /out/pooling ./cmd/pooling

# ---------- runtime ----------
FROM debian:bookworm-slim

# curl is here for the HEALTHCHECK below. A distroless base would be smaller
# but has no shell and no curl, so the healthcheck could not run — and next to
# a ~60 MB Go binary with h3's C code statically linked, the base image size
# is not the thing worth optimising.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*

# Non-root. The service needs no write access to anything.
RUN useradd --system --no-create-home --uid 10001 pooling

COPY --from=build /out/pooling /usr/local/bin/pooling

USER 10001
EXPOSE 8080

# Readiness and liveness are deliberately different endpoints: /readyz starts
# failing the moment SIGTERM arrives so the load balancer stops routing new
# joins, while /healthz keeps passing because the process IS alive and is still
# serving the streams it already holds. Probing /readyz here would make the
# orchestrator kill the container mid-drain.
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
    CMD curl -fsS http://localhost:8080/healthz || exit 1

# SIGTERM starts the drain (04 §2.2), so give the container longer than
# SHUTDOWN_DRAIN to stop. docker's default is 10s, which would SIGKILL partway
# through a 60s drain and drop every held stream — the exact failure the drain
# exists to prevent. Set --stop-timeout, or stop_grace_period in compose.
STOPSIGNAL SIGTERM

ENTRYPOINT ["/usr/local/bin/pooling"]
