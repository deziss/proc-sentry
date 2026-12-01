# Feature Specification: Reliability & Robustness Hardening

**Feature Branch**: `001-reliability-hardening`

**Created**: 2026-11-30

**Status**: Draft

**Input**: User description: "plan to enhance, make it reliable, robust; use skills accordingly; also use multiple sub agents"

## Scope

Proc-Sentry is a production Prometheus exporter that reads `/proc` on Linux hosts and exports the
Top N processes by CPU, memory and disk I/O. It is deployed as a DaemonSet and via Docker Compose,
and it is expected to run unattended for months.

This feature does **not** add monitoring capabilities. It makes the *existing* capability correct,
self-healing, observable and safe to leave running. Every requirement below traces to a defect that
was reproduced or verified against the code and its vendored dependencies (see the Defect Register
in [`research.md`](./research.md), IDs `F-01`…`F-24`).

## User Scenarios & Testing *(mandatory)*

### User Story 1 - The exporter never dies or corrupts its own data under concurrency (Priority: P1)

An SRE runs proc-sentry on a busy node with 10,000 processes and two Prometheus servers scraping it
at different intervals. Over a 30-day soak the pod never restarts, the race detector reports nothing,
and no scrape returns a partial or malformed metric family. A process that gives itself a name
containing invalid UTF-8 bytes does not take the exporter down.

**Why this priority**: This is the only story where the current behaviour is *actively wrong* rather
than merely fragile. Two verified defects exist today: `Collect()` writes the resolved `ports` value
into `Process` structs that are simultaneously owned by the background collection loop (data race),
and `Collect()` uses `MustNewConstMetric`, which **panics** — and the client library gathers collectors
in a worker goroutine with no `recover()`, so a panic terminates the whole process. An unprivileged
local user can crash the exporter on every scrape simply by naming their process with non-UTF-8 bytes,
because `command` and `full_path` labels come straight from `/proc`.

**Independent Test**: Run `go test -race ./...` on Linux against a test that starts the collection loop
and 8 concurrent `Collect()` callers for 2,000 iterations; then run a test whose fixture process has
`comm` containing invalid UTF-8 and assert `/metrics` returns HTTP 200 with the offending label
sanitised. Both are self-contained and require no cluster. Delivers: a crash-free, race-free exporter.

**Acceptance Scenarios**:

1. **Given** a populated snapshot and `ENABLE_PORTS=true`, **When** two scrapes run concurrently while
   the collection loop is also running, **Then** the race detector reports zero races and both responses
   contain identical, complete metric families.
2. **Given** a process whose `comm` is not valid UTF-8, **When** Prometheus scrapes, **Then** the scrape
   succeeds (HTTP 200), the label value is sanitised to valid UTF-8, and `proc_scrape_errors_total` is
   not incremented (it is a sanitised value, not a failure).
3. **Given** any internal failure inside metric construction, **When** Prometheus scrapes, **Then** the
   exporter process is still alive afterwards and the failure is visible in logs and in an error counter.
4. **Given** a snapshot whose only entries have a CPU value of `NaN`, **When** Prometheus scrapes,
   **Then** the scrape completes and the exporter stays up.

---

### User Story 2 - Reported CPU percentage is correct and survives PID reuse (Priority: P1)

An on-call engineer compares proc-sentry's `proc_process_top_cpu_percent` against `top`/`ps` and gets
the same number within one sample interval, on machines that also run virtual machines. A long-lived
process that keeps its identity across scrapes never shows an impossible spike or a negative-looking
drop, and a short-lived process that inherits a recycled PID does not inherit its predecessor's CPU.

**Why this priority**: CPU is the metric people page on. A wrong value is worse than a missing value
because it is believed. Three verified defects: the system-time denominator is built from
`CPUTotal` which already includes `Guest`/`GuestNice`, double-counting guest time on any host running
VMs; process CPU state is keyed by PID alone, so PID reuse silently attributes stale cumulative ticks
to a brand-new process; and when the system-time delta is non-positive the code substitutes `1`,
turning a bad sample into a plausible-looking, wildly inflated percentage.

**Independent Test**: A table-driven unit test over the extracted CPU calculation, driven by synthetic
tick samples, covering guest time, PID reuse, counter non-monotonicity, a missing previous sample,
and single- and multi-core normalisation. Runs on any OS in milliseconds. Delivers: trustworthy CPU
ranking, which is the exporter's core promise.

**Acceptance Scenarios**:

1. **Given** a system whose `cpu` aggregate line carries non-zero `guest` time, **When** a process burns
   exactly one core, **Then** the exported value is ~100% and does not shrink because guests ran.
2. **Given** PID 123 exits after accumulating 5,000 ticks and a new process is later observed at PID 123
   with 10 ticks, **When** the next scrape is computed, **Then** the new process reports ~0%, not a
   delta against 5,000 ticks.
3. **Given** two consecutive samples where system time does not advance (clock or `/proc` anomaly),
   **When** the collection pass runs, **Then** CPU values are withheld for that interval, an internal
   error counter increases, and no inflated value is exported.
4. **Given** a process seen for the first time, **When** the first interval elapses, **Then** no CPU value
   is exported for it (a delta requires two samples) rather than a fabricated zero.

---

### User Story 3 - A broken deployment is detectable and self-healing (Priority: P1)

A node's `/proc` mount degrades, or the apparmor ptrace denial returns after a kernel update, or the
collection loop wedges. Prometheus stops receiving data within one scrape interval, Kubernetes restarts
the pod, and an alert fires naming the node. Nobody discovers the gap only when a dashboard looks
suspiciously flat.

**Why this priority**: Today the exporter can be completely non-functional while still answering
`HTTP 200` on a hard-coded `/health`, and the Kubernetes manifest defines **no probes at all**. Worse,
because `Collect()` replays the last snapshot, a loop that stopped updating still serves the old data
with fresh timestamps — a silent plateau that looks like a stable system. Without liveness, readiness,
and freshness reporting, every other reliability improvement in this plan is unverifiable in the field.

**Independent Test**: Start the exporter against a fixture `/proc` tree, stop the collection loop, and
assert `/readyz` transitions to non-200 within `3 × SCRAPE_INTERVAL` while `/healthz` still returns 200
and `proc_exporter_snapshot_age_seconds` climbs. Then assert `k8s-manifest.yaml` passes
`kubectl apply --dry-run=client` and declares startup, liveness and readiness probes. Delivers:
automated recovery and alertable failure signal.

**Acceptance Scenarios**:

1. **Given** the collection loop has not produced a snapshot for more than `3 × SCRAPE_INTERVAL`,
   **When** Kubernetes probes readiness, **Then** the probe fails and the pod is removed from the Service.
2. **Given** N consecutive collection failures, **When** the threshold is crossed, **Then** liveness fails
   and the container is restarted rather than serving a stale snapshot indefinitely.
3. **Given** a cold start, **When** Prometheus scrapes before the second collection pass, **Then**
   readiness reports not-ready and the exporter is not marked available.
4. **Given** the exporter is wedged, **When** an operator queries it, **Then** a single metric
   (`proc_exporter_last_scrape_success`) identifies the failing node by name.

---

### User Story 4 - Scrape cost is bounded and independent of host load (Priority: P2)

The exporter answers `/metrics` in single-digit milliseconds even on a node with 10,000 processes and
processes holding thousands of file descriptors. Collection work happens on the collection schedule,
never inside the scrape, and a slow attribute lookup can degrade gracefully instead of stalling a scrape.

**Why this priority**: The README promises "instant HTTP responses regardless of process count", but
port resolution — which calls `FileDescriptorTargets()`, a full `readdir` plus one `readlink` per
descriptor — runs for up to `4 × TOP_N` (default 160) processes **inside `Collect()`**, i.e. on every
scrape. Expensive `/proc` reads (`exe` readlink, `cgroup`) also run for every process on every interval
even though they only become labels on emitted winners. This is a scalability cliff and an
operator-visible latency source, not a theoretical concern.

**Independent Test**: A benchmark that builds a fixture tree with 2,000 fake processes (some with
socket descriptors) and asserts `Collect()` duration is independent of process count and that all
`/proc` reads occur during the collection pass. Delivers: predictable scrape latency.

**Acceptance Scenarios**:

1. **Given** a host with 10,000 processes, **When** Prometheus scrapes, **Then** response time stays
   under 25 ms at the 99th percentile.
2. **Given** `ENABLE_PORTS=true` and a winner holding 50,000 file descriptors, **When** the collection
   pass runs, **Then** the pass completes within its configured budget and, if exceeded, port attributes
   are omitted with a recorded reason instead of blocking.
3. **Given** ptrace permission is denied, **When** port resolution fails, **Then** the exporter records
   and logs a distinct, throttled diagnostic instead of silently exporting empty `ports` forever.

---

### User Story 5 - Misconfiguration fails loudly at startup instead of silently (Priority: P2)

An operator sets `ENABLE_PORTS=0` intending to disable the expensive port scan and it stays enabled.
Or a fleet is deployed from a Compose file and every node reports `hostname="my-host"`, collapsing
hundreds of nodes onto one time series. Both happen today, silently.

**Why this priority**: Silent misconfiguration produces data that looks valid while being wrong, and
the Compose default is actively harmful in any multi-host fleet. `ENABLE_DISK_IO` / `ENABLE_PORTS`
accept only the exact string `"false"`, so `0`, `no`, and `False` all leave the feature **on**. The
shipped Compose file sets `PROC_HOSTNAME=${HOSTNAME:-my-host}`, so any host without an exported
`HOSTNAME` variable in the invoking shell reports the literal label `my-host`.

**Independent Test**: A table-driven config test over `0/1/true/false/yes/no/TRUE/FALSE/""/garbage`
asserting accepted values parse and anything else is a startup error naming the variable and the bad
value; plus a test asserting a non-numeric `METRICS_PORT` and a nonexistent `PROCFS_PATH` are rejected.
Delivers: operators get an immediate, actionable error.

**Acceptance Scenarios**:

1. **Given** `ENABLE_PORTS=0`, **When** the exporter starts, **Then** it exits non-zero with a message
   naming `ENABLE_PORTS` and the value it could not parse.
2. **Given** `METRICS_PORT=http`, **When** the exporter starts, **Then** startup fails with a clear error.
3. **Given** the shipped Compose file applied unmodified on two different hosts, **When** both scrape
   targets are queried, **Then** their `hostname` labels differ and are never the literal `my-host`.
4. **Given** any configuration error, **When** the process exits, **Then** the message states the
   variable, the received value, and the accepted form.

---

### User Story 6 - Metric shape is stable and time-series cost is bounded (Priority: P2)

A platform team runs proc-sentry across 200 nodes and its Prometheus TSDB shows proc-sentry contributing
a predictable, bounded number of series. A process that keeps running does not generate a new series
every time its rank shifts or it opens another listening socket.

**Why this priority**: The current label set `{pid,user,command,runtime,rank,hostname,container_id,ports,full_path}`
makes rank and volatile attributes part of series identity. A process moving from rank 3 to rank 4 is a
new time series; a process that starts listening on another port is a new time series. Series churn is
the main operational cost of a process exporter and directly threatens the project's stated goal of
avoiding a cardinality explosion. Two further contract defects: cumulative disk counters are exported
as `GaugeValue` so `rate()` is semantically wrong, and `proc_processes_scraped_total` is a gauge wearing
a counter's name while its `runtime` label is hard-coded to `"host"`, so the documented per-runtime
breakdown has always been wrong.

**Independent Test**: A test that runs 20 collection passes with a rank-shuffling process set and asserts
the emitted label-set cardinality does not grow between passes under the new schema, plus a contract
document test asserting every emitted metric name and label appears in
[`contracts/metrics.md`](./contracts/metrics.md). Delivers: bounded, explainable TSDB growth.

**Acceptance Scenarios**:

1. **Given** the v1-compatible schema (default), **When** the exporter is deployed unchanged, **Then**
   existing Grafana dashboards keep working exactly as before.
2. **Given** `METRIC_SCHEMA=v2`, **When** Prometheus scrapes, **Then** `rank`, `ports` and `full_path` are
   no longer labels on the top-N series, disk metrics are true counters with a `_total` suffix, and the
   volatile attributes are available from a separate info-style metric.
3. **Given** either schema, **When** a scrape is served, **Then** the exporter's own self-monitoring metrics
   are complete enough to alert on collection failure, panic, and staleness.
4. **Given** `TOP_N=500`, **When** the exporter serves a scrape, **Then** total series emitted is bounded
   by a documented formula and stays within the declared memory limit.

---

### User Story 7 - Every risky path is covered by an automated test (Priority: P2)

A contributor changes the CPU calculation or the top-N selection and CI tells them within four minutes
whether they broke production behaviour, including on code that is Linux-specific, even though the
project is developed from Windows laptops.

**Why this priority**: The project constitution mandates "Test-Backed Changes", yet `Collect`, `collect`,
`collectSafe`, `Run`, `ReadProcess`, `ResolvePortsSafely` and all of `main.go` have **zero** coverage, and
there is **no CI configuration at all**. The race detector cannot even run on the developer's machine
(`-race requires cgo` on this Windows host, verified). Reliability work without CI enforcement decays
immediately. A synthetic `/proc` fixture tree was verified to work with `prometheus/procfs` on Windows,
which removes the usual excuse that this code cannot be unit tested.

**Independent Test**: Push a branch that intentionally breaks the CPU delta and confirm CI fails on the
Linux job; push a data race and confirm `-race` fails it. Delivers: durable protection for everything
delivered by the other stories.

**Acceptance Scenarios**:

1. **Given** a pull request, **When** CI runs, **Then** `go test -race ./...` executes on Linux, and build
   plus `go vet` execute for `linux`, `windows` and `darwin`.
2. **Given** the collector's hard-coded `procfs.NewFS(cfg.ProcFSPath)`, **When** a test wants to drive
   `collect()` deterministically, **Then** it can inject a fixture root or a fake reader without touching
   global state and without new third-party dependencies.
3. **Given** the `cmd/test-accuracy` benchmark, **When** CI builds `./...`, **Then** it is not compiled as
   part of the ordinary build and cannot be mistaken for a passing test.
4. **Given** `gofmt`, `go vet`, and lint, **When** CI runs, **Then** violations fail the build.

---

### User Story 8 - Deployments are reproducible, hardened and documented (Priority: P3)

An engineer can name the exact image digest running on any node six months from now, roll back
deterministically, and read documentation whose environment variables, defaults and metric names match
the binary. The container is pinned, non-root where possible, drops capabilities it does not need, and
ships one dashboard rather than two drifting copies.

**Why this priority**: Lower risk than P1/P2 but it is what turns a correct binary into a maintainable
service, and the project's own constitution (Principle IV, Reproducible Builds) is currently violated:
`image: deziss/proc-sentry:latest` with `imagePullPolicy: Always`, an unpinned `golang:1.24-alpine`
builder, `.dockerignore` containing only `graphify-out/` (so `.git` history and `main.go.bak` enter the
build context), and docs that disagree with the code.

**Independent Test**: Build the image twice from the same commit and compare digests; inspect
`docker inspect` output for the version stamp; run a doc-consistency check that every env var in
`config.go` is documented with the same default. Delivers: auditable, rollbackable operations.

**Acceptance Scenarios**:

1. **Given** the same commit, **When** the image is built twice, **Then** the resulting digests match and the
   published tag is immutable and non-`:latest`.
2. **Given** the Kubernetes manifest, **When** applied, **Then** it requests resources, drops all
   capabilities before adding `SYS_PTRACE`, sets `readOnlyRootFilesystem`, declares probes and tolerations,
   and carries a version label matching the image tag.
3. **Given** the documented configuration table, **When** compared against `config/config.go`, **Then**
   every variable, default and valid range matches exactly, and no legacy `ATOP_` name appears anywhere.
4. **Given** a Grafana user importing the dashboard, **When** they look at the repo, **Then** exactly one
   canonical dashboard exists and every panel queries a metric the exporter actually emits.

---

### Edge Cases

- **PID reuse between scrapes.** Identity must include process start time, not just PID.
- **Process vanishes mid-read.** `/proc/<pid>/stat` disappears between `AllProcs()` and the per-process
  read; the process must be skipped without failing the whole pass or logging unthrottled errors.
- **Invalid UTF-8 in process names or paths.** `/proc` contents are arbitrary bytes; labels must be
  sanitised before they reach the Prometheus registry, never panicking.
- **`NaN`/`+Inf` values.** A degenerate sample must not be exported in a way that produces an error.
- **`/proc` unreadable or not mounted** at the configured `PROCFS_PATH`: fail fast at startup with an
  actionable message rather than starting and serving nothing.
- **Clock anomalies**: NTP steps, suspend/resume, or a `/proc/stat` delta of zero or less.
- **Very large hosts**: 10,000+ processes, processes with tens of thousands of file descriptors, and
  `TOP_N` at its maximum of 500 — bounded CPU, memory and series count.
- **cgroup v1 and v2 layouts**, including systemd-migrated hosts where the container ID appears in a
  `cri-containerd-<id>.scope` component, and paths that contain 12-hex-character substrings that are
  **not** container IDs.
- **Users not present in `/etc/passwd`** (NSS, LDAP, container-created UIDs): fall back to the numeric
  UID, and reflect users added after startup rather than caching forever.
- **Two Prometheus servers scraping simultaneously**, and a scrape arriving during graceful shutdown.
- **Repeated SIGTERM** during a slow shutdown must not panic.
- **Fixture-portability**: tests must run on Linux with real `/proc` and on Windows with synthetic trees.

## Requirements *(mandatory)*

### Functional Requirements

**Correctness**

- **FR-001**: The system MUST NOT mutate shared state while serving a scrape; concurrent scrapes and
  collection passes MUST run race-free under `go test -race`. (resolves `F-01`)
- **FR-002**: The system MUST NOT terminate due to any error arising during metric construction; failures
  MUST be contained and reported. (resolves `F-02`)
- **FR-003**: The system MUST sanitise every label value derived from `/proc` to valid, length-bounded
  UTF-8 before registration. (resolves `F-03`)
- **FR-004**: The system MUST identify processes by PID **and** start time so that PID reuse cannot
  corrupt CPU deltas. (resolves `F-04`)
- **FR-005**: The CPU denominator MUST exclude guest time so that it is not double-counted. (resolves `F-05`)
- **FR-006**: When a CPU delta cannot be computed, the system MUST withhold the value and record the
  reason; it MUST NOT substitute a fabricated denominator. (resolves `F-06`)
- **FR-007**: The system MUST NOT export a CPU value for a process observed for the first time.
- **FR-008**: Cumulative disk metrics MUST be exported with a type and name that make `rate()` correct.
  (resolves `F-15`)

**Availability & self-observation**

- **FR-009**: The system MUST expose a liveness signal that reflects the health of the collection loop and
  a readiness signal that reflects snapshot freshness, as separate endpoints. (resolves `F-07`)
- **FR-010**: The system MUST export the age of the current snapshot and the success of the last
  collection, so that a stalled loop is distinguishable from a healthy idle host. (resolves `F-08`)
- **FR-011**: The system MUST emit `proc_exporter_build_info` exposing version, commit, build date and Go
  version.
- **FR-012**: Repeated termination signals MUST NOT cause a panic or a double close.
- **FR-013**: The system MUST exit non-zero at startup if `/proc` at the configured path is unusable,
  with an error naming the path and the underlying cause.
- **FR-014**: Error logging MUST be rate-limited per error class so that a persistent failure cannot flood
  the log while still being visible. (resolves `F-19`)

**Performance & bounds**

- **FR-015**: All `/proc` reading MUST happen on the collection schedule; the scrape path MUST NOT read
  `/proc`. (resolves `F-13`)
- **FR-016**: The system MUST resolve expensive label attributes (`full_path`, `container_id`, `ports`)
  only for processes it will actually emit, and MUST honour a bounded time budget for port resolution.
- **FR-017**: Scrape response time MUST remain below 25 ms p99 on a 10,000-process host at default `TOP_N`.
- **FR-018**: A per-process read failure MUST be tolerated individually without failing the collection pass.

**Configuration**

- **FR-019**: All boolean variables MUST be parsed with standard boolean semantics, and any unparseable
  value MUST abort startup naming the variable and value. (resolves `F-09`)
- **FR-020**: `METRICS_PORT` MUST be validated as a usable TCP port.
- **FR-021**: The user map path MUST be configurable, reloaded when the file changes, and MUST fall back
  to the numeric UID when a user is absent. (resolves `F-18`)
- **FR-022**: The `hostname` label MUST default to a per-node unique value, and no shipped manifest may
  produce a shared placeholder value across nodes. (resolves `F-10`)

**Contract**

- **FR-023**: Every emitted metric and label MUST be documented in a single contract file, and the existing
  dashboards MUST reference only documented metrics. (resolves `F-22`)
- **FR-024**: A schema-stable metric set MUST be available behind an opt-in flag, keeping the current shape
  as the default so no existing dashboard breaks. (resolves `F-14`)
- **FR-025**: `proc_processes_scraped_total` MUST stop using a counter suffix for a gauge, and its
  `runtime` label MUST report the actual per-runtime count. (resolves `F-16`)

**Verification & operations**

- **FR-026**: The risky code paths (`Collect`, collection pass, process read, port parsing, CPU maths)
  MUST be covered by automated tests that run without a live `/proc`, using injectable fixtures.
  (resolves `F-20`)
- **FR-027**: CI MUST enforce tests with the race detector on Linux, cross-platform builds, formatting,
  vet and lint, on every pull request. (resolves `F-21`)
- **FR-028**: Container images MUST be pinned and reproducible, MUST carry a version stamp, and MUST
  provide a working healthcheck that functions without a shell in the image. (resolves `F-11`)
- **FR-029**: The Kubernetes manifest MUST define startup, liveness and readiness probes, resource
  requests and limits, capability drops, and tolerations, and MUST be deployable to every node type in
  scope. (resolves `F-12`)
- **FR-030**: Repository hygiene artifacts (`main.go.bak`, duplicate dashboards, build context leaks)
  MUST be removed or ignored, and a license file MUST exist to match the declared MIT license.
  (resolves `F-23`, `F-24`)

### Key Entities

- **Process Sample** — one process at one instant: identity (PID, start time), owner, command,
  cumulative CPU, RSS, cumulative disk read/write, container identity, listen ports, executable path.
  Identity must survive PID reuse; attribute fields must be immutable once in a snapshot.
- **Tick Ledger** — the previous interval's cumulative CPU keyed by process identity (not PID alone),
  used to compute deltas. Bounded by the live process set; must not grow unboundedly.
- **Snapshot** — the immutable, timestamped, sequence-numbered set of Process Samples published by a
  collection pass and the *only* thing a scrape reads. Its age is a first-class health signal.
- **Selection (Top-N Union)** — the union of the top N samples across the four ranking dimensions, at
  most `4 × TOP_N` members, deterministic under ties.
- **Configuration** — validated, immutable startup inputs with exactly one canonical spelling per knob.
- **Exporter Self-State** — version, last collection success, last error, snapshot age, panic count; the
  data behind liveness, readiness and alerting.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: `go test -race ./...` on Linux reports zero data races across a stress test with 8
  concurrent scrapes running during active collection (today: at least one race exists on the shared
  `ports` field).
- **SC-002**: A 24-hour soak with continuous scrapes and process churn produces **zero** container
  restarts caused by the exporter itself, and `proc_scrape_panics_total` remains 0.
- **SC-003**: Feeding the exporter a process whose name contains invalid UTF-8 results in a successful
  scrape; today that input panics metric construction and kills the process.
- **SC-004**: Exported CPU values are within ±5 percentage points of `top`'s per-core reading for a
  controlled single-core burn, on a host concurrently running at least one virtual machine.
- **SC-005**: A PID-reuse scenario in a test produces ≤1 percentage point of error, versus an unbounded
  error today.
- **SC-006**: An injected collection failure causes readiness to fail and an alert to fire within
  `3 × SCRAPE_INTERVAL` (default 15 s), and the pod to be restarted automatically — versus indefinite
  silent staleness today.
- **SC-007**: `/metrics` p99 latency stays under 25 ms on a synthetic 10,000-process fixture with
  `TOP_N=40`, and `Collect()` performs no `/proc` reads.
- **SC-008**: 100% of boolean configuration typos (`0`, `no`, `False`, `yes`, `garbage`) are either
  accepted unambiguously or rejected at startup — versus 6 of 8 silently enabling an expensive feature
  today.
- **SC-009**: Series emitted per node at default `TOP_N=40` is bounded by the documented formula and
  measured in CI; under the v2 schema, a rank change or a port change creates **zero** new series.
- **SC-010**: CI runs on every pull request, completes in under 6 minutes, and fails on an intentionally
  introduced race, an intentionally broken CPU delta, or a formatting violation.
- **SC-011**: Two consecutive image builds from the same commit produce identical digests; published tags
  are version-pinned; the running version is queryable from `/metrics` alone.
- **SC-012**: Every environment variable in `config/config.go` appears in the documentation with a
  matching default, verified by an automated check; zero `ATOP_` references remain.

## Assumptions

- Proc-sentry remains a single Go binary with `prometheus/client_golang` and `prometheus/procfs` as its
  only runtime dependencies; this plan adds **no new third-party dependencies**.
- Linux is the only supported runtime target; Windows and macOS are build-and-test-host targets only,
  used for development and CI.
- Breaking metric changes are **opt-in**: the default configuration preserves today's exact metric and
  label shape so the two existing Grafana dashboards keep working; the corrected schema is enabled with
  one environment variable. (Decision taken in the absence of a stakeholder answer; reversible in
  [`research.md`](./research.md) D-06.)
- Kubernetes (DaemonSet) and Docker Compose are the deployment targets to harden, with GitHub Actions
  added for CI. Bare-metal systemd is documented but not first-class in this feature.
- The exporter keeps read-only access to the host's `/proc` and the `SYS_PTRACE` capability; this feature
  does not attempt to remove that requirement, only to fail loudly when it is denied.
- `/metrics` stays unauthenticated (normal for a network-isolated exporter); exposure control stays a
  network-level concern, which the manifest will document explicitly.
- Existing Speckit tooling (`.specify/`) stays in place; this feature's artifacts live in this directory.
