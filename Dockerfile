# syntax=docker/dockerfile:1

# Stage 1: Build
FROM golang:1.24-alpine AS builder

WORKDIR /app

# Version metadata is stamped into proc_exporter_build_info. CI passes the real
# values; a plain `docker build` still produces an honest "dev" build.
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown

# Dependencies are cached independently of the source tree.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO is disabled so the binary is fully static and the -race detector is not
# silently implied; GOFLAGS=-trimpath keeps build paths out of panics. The
# architecture is inherited from the builder platform, so `docker buildx build
# --platform linux/arm64,linux/amd64` works without extra flags.
RUN CGO_ENABLED=0 GOOS=linux \
    go build -trimpath -ldflags "-s -w \
      -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
      -o /out/proc-sentry .

# Sanity-check the artifact so a broken build fails here rather than at first scrape.
# flag.Parse exits 2 on -h, so only grep's status matters in this pipeline.
RUN test -x /out/proc-sentry && /out/proc-sentry -h 2>&1 | grep -q healthprobe

# Stage 2: Runtime
# scratch keeps the attack surface to the single static binary. The exporter only
# reads /proc, so it needs no shell, no libc and no CA bundle.
FROM scratch

COPY --from=builder /out/proc-sentry /proc-sentry

# Numeric non-root UID. Reading /proc/stat, /proc/meminfo and most of /proc/<pid>
# works unprivileged; /proc/<pid>/exe and fd links degrade gracefully instead of
# failing the scrape (see collector.resolveAttributes).
USER 65534:65534

# Default port, overridable with METRICS_PORT at runtime.
ENV METRICS_PORT=9105
EXPOSE 9105

# The probe is the exporter binary itself, so it works without a shell.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/proc-sentry", "-healthprobe"]

ENTRYPOINT ["/proc-sentry"]
