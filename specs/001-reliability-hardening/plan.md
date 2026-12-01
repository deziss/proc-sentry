# Implementation Plan: Reliability & Robustness Hardening

**Branch**: `001-reliability-hardening` | **Date**: 2026-11-30 | **Spec**: [spec.md](./spec.md)

**Input**: Feature specification from [`specs/001-reliability-hardening/spec.md`](./spec.md)

**Status**: Approved for implementation (P0/P1 phases in progress)

## Summary

Proc-Sentry is a Go Prometheus exporter that reads Linux `/proc` and exports the Top N processes by
CPU, memory and disk I/O, enriched with container ID and listening ports. It is deployed as a
Kubernetes DaemonSet and via Docker Compose and is expected to run unattended.

A verified defect register of 24 findings ([`research.md`](./research.md)) shows the exporter is
functionally rich but operationally unsafe. Three are process-killing or data-corrupting: `Collect()`
mutates snapshot-owned structs while the collection loop owns them (data race); `Collect()` builds
metrics with `MustNewConstMetric`, which panics on invalid label values, and neither
`client_golang`'s collect worker nor `promhttp` in the vendored versions recovers panics, so **a
panic in `Collect()` terminates the exporter**; and CPU deltas are keyed by PID alone, so PID reuse
silently produces nonsense percentages. In parallel there is no CI, no probes, no coverage of any
collection path, and configuration that fails silently.

The plan is: **contain** (`Collect()` becomes read-only and panic-contained), **correct** (process
identity, CPU denominator, metric types), **observe** (real liveness/readiness plus snapshot-age and
success metrics), **validate** (fail-fast config, injectable `/proc` for tests), **bound** (all `/proc`
work moves onto the collection schedule), then **enforce** (fixture-based tests, GitHub Actions CI)
and **harden** (pinned images, probes, docs/contract convergence).

Constraints respected: no new third-party dependencies; default metric shape unchanged so existing
dashboards keep working (corrected shape is opt-in via `METRIC_SCHEMA=v2`); Linux is the only runtime
target while Windows/macOS remain build-and-test hosts.

## Technical Context

**Language/Version**: Go 1.24.2 (`go.mod`; toolchain in use is go1.27.0)

**Primary Dependencies**: `github.com/prometheus/client_golang v1.23.2` (direct),
`github.com/prometheus/procfs v0.19.2` (indirect — promoted to direct once `container/` and
`collector/` call it through an injectable seam). **No other dependencies are added.**

**Storage**: none (in-memory snapshot + previous-interval tick ledger)

**Testing**: standard `testing`, `net/http/httptest`, table-driven tests over synthetic `/proc` fixture
trees, `testing.F` fuzz targets, `go test -race` on Linux, benchmarks for scrape-cost regression

**Target Platform**: Linux amd64/arm64 containers (DaemonSet, Docker Compose) with read-only host
`/proc`; development and CI also on Windows amd64 and macOS

**Project type**: `service` (long-running daemon / Prometheus exporter)

**Paths**:

- Source: `collector/` (`collector.go`, `process.go`, `ports.go`), `config/config.go`,
  `container/detect.go`, `internal/usermap.go`, `main.go`
- Tests: colocated `*_test.go` plus `testdata/proc/**` fixture trees
- New: `.github/workflows/ci.yml`, `Makefile`, `contracts` doc under this spec directory
- Removals: `main.go.bak`, duplicate Grafana JSON

**Development loop** (this repository is developed from Windows; the exporter only runs on Linux):

```bash
# Windows dev host — build + format + vet + cross-compile checks
GOOS=linux go build ./... ; go vet ./... ; gofmt -l .
# Linux (container or VM) — the real gate, including the race detector
go test -race -cover ./...
```

`go test -race` **cannot** run on the Windows dev host: the CGO free-threaded runtime does not support
`-race`. Verification of FR-001/SC-001 therefore happens in the Linux CI job (see
[`quickstart.md`](./quickstart.md)).

## Architecture Decisions

**One writer, many readers.** The collection loop is the *only* code that builds or mutates
`Process` values and the previous-ticks ledger. It publishes an immutable `*Snapshot` through a single
atomic store. `Collect()` loads it, ranks, and emits. Nothing in the scrape path writes to anything.
This removes `F-01` structurally rather than by adding a lock around a shared mutable field.

**Panic containment at the collector boundary.** `Collect()` wraps its body in `defer recover()`,
records the event on `proc_scrape_panics_total` with the panic site, logs it rate-limited, and returns
having written whatever it completed successfully. Metric construction switches from
`MustNewConstMetric` to `NewConstMetric` with per-metric error accounting, so a bad label is an
accounted error, not a lost scrape. Containment is *not* a substitute for sanitisation: label values
derived from `/proc` are normalised to valid, length-bounded UTF-8 before construction, so the panic
path should never be reached in normal operation.

**Injectable `/proc` seam.** `procfs.NewFS(path)` already accepts any directory path and parses
synthetic trees correctly (verified: `Stat`, per-PID `Stat`/`NewStatus`/`IO`/`Comm`/`Cgroups`, and
per-PID `NetTCP` all parse from fixtures on Windows). The collector holds a `procSource` interface
(`FS() procfs.FS`, `AllProcs()`) defaulting to the real `PROCFS_PATH`; tests inject a fixture root.
This is what makes the previously untestable paths testable without new dependencies.

**Two endpoints, two meanings.** `/healthz` = the process and HTTP server are responsive.
`/readyz` = the collection loop has published a fresh snapshot and has not failed repeatedly. Liveness
is driven by the collection loop's own consecutive-failure counter and by a watchdog deadline, so a
wedged loop restarts the pod instead of replaying stale data with fresh timestamps.

**Contract first.** [`contracts/metrics.md`](./contracts/metrics.md) is the single source of truth for
metric names, types, labels and cardinality. Dashboards and docs are reconciled to it, and a test
asserts the exporter emits nothing undocumented.

## Complexity Tracking

> Fill **only** if a constitution violation requires justification.

No new dependencies are introduced and no new abstraction exists without a verified need:

| Violation | Why Necessary | Simpler Alternative Rejected |
|-----------|---------------|------------------------------|
| `procSource` interface wrapping `procfs.FS` (Principle III: "clear boundaries") | `procfs.NewFS(cfg.ProcFSPath)` is hard-coded inside the collection path, so `collect()` cannot be tested deterministically; the constitution (Principle II) mandates test-backed changes. Verified `procfs` parses synthetic trees, so the seam is 2 methods. | Direct `procfs` calls with an integration test against real `/proc`: rejected — non-deterministic, Linux-only, cannot express PID reuse, invalid UTF-8, zero-delta, or guest-time cases. |
| `METRIC_SCHEMA=v2` opt-in flag | `rank`, `ports` and `full_path` in the label set cause unbounded series churn (SC-009), but removing them by default breaks the two shipped dashboards. | Change labels unconditionally: rejected — breaks running dashboards for every existing user. Keep the churn forever: rejected — defeats the exporter's stated cardinality goal. |

## Phases

### Phase 0 — Guardrails first (no behaviour change)

Extract the pure logic so it can be tested before it is changed, and stand up the fixture harness.

1. Extract `computeCPUPercent(prev, cur, sysDelta, cores)` and `processKey{PID, Starttime}` as pure,
   table-testable functions (behaviour preserved exactly, including today's bugs, so the tests are a
   faithful baseline).
2. Add `testdata/proc` fixture trees and a `fixture.go` helper (`//go:build !windows || true` safe)
   that writes `stat` (52 fields), `status` (`Uid:`/`Gid:` lowercase `id`), `io`, `comm`, `cgroup`,
   `net/tcp`.
3. Add `Makefile` and a red-but-skipped CI skeleton so the later gate has somewhere to live.

**Exit**: `go test ./...` green with CPU-maths baseline tests covering guest time, PID reuse, non-positive
system delta, and first-observation.

### Phase 1 — P0: stop the bleeding (correctness & survivability)

- `Collect()` becomes read-only: ports are resolved during the collection pass (or on a private copy of
  the winners) so no shared `Process` is ever written from the scrape path. (FR-001, SC-001)
- `Collect()` recovers panics, counts them, and switches to `NewConstMetric` + error accounting.
  (FR-002)
- Label sanitisation: valid UTF-8, control characters stripped, length-capped. (FR-003, SC-003)
- Process identity = `(PID, Starttime)` for the tick ledger. (FR-004, SC-005)
- CPU denominator excludes guest time; non-positive deltas withhold values instead of substituting `1`;
  first-observation processes emit no CPU. (FR-005..FR-007, SC-004)

**Exit**: race stress test passes under `-race`; invalid-UTF-8 fixture leaves the exporter alive; CPU
table tests updated to the corrected expectations.

### Phase 2 — P1: operability

- `/healthz` + `/readyz` with real semantics; consecutive-failure counter; watchdog deadline.
  (FR-009, SC-006)
- `proc_exporter_snapshot_age_seconds`, `proc_exporter_last_scrape_success`,
  `proc_exporter_build_info`; register self-metrics through the collector's `Describe`/`Collect` so a
  single registry path owns them. (FR-010, FR-011)
- Fail-fast startup validation of `PROCFS_PATH`, `METRICS_PORT`; booleans via `strconv.ParseBool`.
  (FR-013, FR-019, FR-020, SC-008)
- Rate-limited per-class error logging; per-process read failures tolerated individually.
  (FR-014, FR-018)
- Graceful shutdown hardened against repeated signals. (FR-012)

**Exit**: fixture test drives staleness → `/readyz` goes non-200 while `/healthz` stays 200; config table
test covers all 8 boolean spellings.

### Phase 3 — P2: performance & contract

- All `/proc` reads move to the collection pass; expensive attributes (`full_path`, `container_id`,
  `ports`) are resolved only for emit candidates, under a bounded time budget. (FR-015..FR-017, SC-007)
- Disk counters exported as true counters with `_total`; `proc_processes_scraped_total` renamed to a
  gauge-correct name with real per-runtime counts. (FR-008, FR-025)
- `METRIC_SCHEMA=v2` label-set stabilisation + info-style volatile-attribute metric, default off.
  (FR-024, SC-009)
- Container ID detection: match container-ID-shaped path components properly (no first-hex-run false
  positives), deduplicate `Detect`/`DetectFromPath`, fuzz target.
- User map: configurable path, reload on change, numeric-UID fallback. (FR-021)

**Exit**: benchmark proves `Collect()` performs zero `/proc` reads and is flat in process count; fuzz
targets run in short mode without new crashers.

### Phase 4 — P2/P3: enforcement, deployment, docs

- `.github/workflows/ci.yml`: Linux job with `go test -race -cover ./...`, cross-platform build matrix
  (`linux/amd64`, `linux/arm64`, `windows/amd64`, `darwin/arm64`), `gofmt`/`go vet`/`golangci-lint`,
  `govulncheck`, image build (no push), doc/contract consistency check.
- `Dockerfile`: pinned builder, `CGO_ENABLED=0`, `-trimpath -ldflags "-s -w -X main.version=..."`,
  non-root, `HEALTHCHECK` using a shell-free probe; `.dockerignore` extended.
- `k8s-manifest.yaml`: startup/liveness/readiness probes, resources, `drop: [ALL]` + `SYS_PTRACE`,
  `runAsNonRoot`, `readOnlyRootFilesystem`, tolerations, version label, pinned image tag.
- `docker-compose.yml`: per-host `PROC_HOSTNAME` fix, healthcheck, resource limits, defaults aligned
  with `config.go`.
- Docs: single canonical dashboard, `main.go.bak` deleted, README/DEPLOYMENT/PERFORMANCE reconciled to
  code, `LICENSE` added.

**Exit**: CI green end-to-end on a branch; `SC-010..SC-012` demonstrable.

## Phase-by-Requirement Mapping

| Phase | Requirements | Success Criteria |
|-------|--------------|------------------|
| 0 | FR-026 (harness) | — |
| 1 | FR-001..FR-007 | SC-001..SC-005 |
| 2 | FR-009..FR-014, FR-019, FR-020 | SC-006, SC-008 |
| 3 | FR-008, FR-015..FR-018, FR-021, FR-024, FR-025 | SC-007, SC-009 |
| 4 | FR-022, FR-023, FR-027..FR-030 | SC-010..SC-012 |

## Project Structure

### Documentation (3 files)

- [`spec.md`](./spec.md) — what and why, 8 user stories, 30 FRs, 12 SCs
- [`plan.md`](./plan.md) — this file: phases, decisions, gates
- [`tasks.md`](./tasks.md) — ordered, dependency-annotated implementation checklist
- Supporting: [`research.md`](./research.md) (defect register `F-01..F-24` + decisions `D-01..D-10`),
  [`data-model.md`](./data-model.md), [`contracts/metrics.md`](./contracts/metrics.md),
  [`quickstart.md`](./quickstart.md)

### Source Tree (unchanged layout)

```text
proc-sentry/
├── main.go                     # wiring, endpoints, lifecycle (currently untested)
├── collector/
│   ├── collector.go            # Collector, Run/collectSafe/collect, Collect/emitTop  <- P0 epicentre
│   ├── process.go              # ReadProcess, pageSize, ProcfsProc retention
│   ├── ports.go                # inode->port resolution via per-PID net view
│   ├── cpu.go                  # NEW (Phase 0): pure CPU maths + processKey
│   ├── snapshot.go             # NEW (Phase 1/2): immutable Snapshot + atomic publication
│   ├── procsource.go           # NEW (Phase 0): injectable /proc seam
│   └── *_test.go               # NEW, plus testdata/proc fixtures
├── config/config.go            # env parsing -> strconv.ParseBool, port/path validation
├── container/detect.go         # cgroup -> container ID (regex hardening + fuzz)
├── internal/usermap.go         # passwd map, reloadable
├── cmd/test-accuracy/main.go   # keep, but build-tagged so `go build ./...` skips it
├── .github/workflows/ci.yml    # NEW
├── Dockerfile / .dockerignore / docker-compose.yml / k8s-manifest.yaml
└── grafana_dashboard.json      # canonical; duplicate removed
```

## Complexity Tracking

*(see the Architecture Decisions table above — the only two tracked exceptions are the `procSource`
seam and the opt-in `METRIC_SCHEMA=v2` flag)*

## Verification Gates

Each phase stops on a red gate; no phase is "done" on inspection alone.

| Gate | Command | Phase |
|------|---------|-------|
| G1 Format/vet | `gofmt -l .` empty; `go vet ./...` clean | every commit |
| G2 Unit | `go test ./...` | every commit |
| G3 Cross-build | `GOOS=linux GOARCH=amd64 go build ./...` + `arm64`, `windows/amd64`, `darwin/arm64` | every commit |
| G4 Race | `go test -race -cover ./...` on Linux | Phases 1-4 |
| G5 Contract/doc | contract consistency test + `ATOP_` absence grep gate | Phase 4 |
| G6 Image | two builds from one commit → identical digest | Phase 4 |
| G7 Manifest | `kubectl apply --dry-run=client -f k8s-manifest.yaml` | Phase 4 |

Baseline measured on 2026-11-30 (Windows dev host): `GOOS=linux go build ./...` **passes**, `go vet`
**clean**, `gofmt -l` **clean**, `go test ./...` **passes** (collector, config, container),
`go test -race ./...` **cannot run** on Windows, `GOOS=linux go test ./...` compiles but cannot execute
here. All four gates therefore run in Linux CI.
