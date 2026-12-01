# Research & Defect Register: Reliability & Robustness Hardening

**Feature**: `001-reliability-hardening` | **Date**: 2026-11-30

Every finding below was **verified directly in source** — the project's code, the vendored dependency
sources in the module cache (`prometheus/procfs@v0.19.2`, `prometheus/client_golang@v1.23.2`), or a
runnable probe. Three independent audit passes were used as *leads only*; several of their claims were
disproved and are recorded in [Disproved Claims](#disproved-claims) so nobody re-introduces them as
"fixes". Line numbers refer to the tree at commit `963ccd1`.

Confidence key: **H** = verified in source or reproduced by probe; **M** = strong inference from
verified facts; **L** = plausible, needs reproduction before acting.

---

## Part 1 — Defect Register

### F-01 · Data race: scrape path writes into collection-owned structs · Critical · H

**Where**: `collector/collector.go` `Collect()` (copies `[]*Process` from the current snapshot) and
`collector/ports.go` `ResolvePortsSafely` (assigns `p.Ports = ...`).

**Fact**: The snapshot holds `[]*Process`. `Collect()` copies the *slice*, so the pointed-to structs are
shared with the live snapshot that the background loop may still be reading and, in the current design,
with the next pass. `ResolvePortsSafely` then **writes** the `Ports` field on those shared structs.
`client_golang`'s `Registry.Gather()` runs each collector's `Collect` in its own goroutine
(`prometheus/registry.go:454-464`, `collectWorker`), and Prometheus servers commonly scrape the same
target from more than one server. Two scrapes, or a scrape overlapping a pass, write and read the same
field with no synchronisation.

**Impact**: A genuine data race; `-race` detects it as soon as such a test exists. Torn or mixed
port lists in output; undefined behaviour under the Go memory model.

**Fix**: Make the scrape path read-only. Resolve ports during the collection pass for the emit
candidates, or resolve onto a private copy of the winners inside `Collect()`. Add a stress test with 8
concurrent `Collect()` callers running while the loop is active (SC-001).

---

### F-02 · A panic in `Collect()` terminates the exporter · Critical · H

**Where**: `collector/collector.go` `emitTop()` → `prometheus.MustNewConstMetric(...)`.

**Verified chain**:

1. `MustNewConstMetric` panics when the label count does not match the desc, and when a label value is
   not valid UTF-8: `prometheus/client_golang@v1.23.2/prometheus/labels.go:166-184`
   (`validateLabelValues` → `panic`) and `value.go:105-133` (`MustNewConstMetric` panics on error).
2. `registry.go` `collectWorker` has **no `recover()`** — verified by reading
   `prometheus/registry.go:454-464`; a panic propagates to the goroutine's top level and kills the
   process.
3. `promhttp.HandlerOpts` in v1.23.2 has **no `RecoverPanic` field** (verified in
   `prometheus/promhttp/http.go` — `HandlerOpts` ends at `EnableOpenMetricsFeature`, `ErrorHandling`
   defaults to `HTTPErrorOnError`). `ErrorHandling` covers *error* returns, not panics. So the HTTP
   layer cannot absorb this either.

**Reachability is real, not theoretical**: label values come straight from `/proc` — `comm` (used for
`command`) and `exe`/`cwd` (used for `full_path`) are arbitrary byte strings chosen by whoever owns the
process. Any local user can name a process with invalid UTF-8 and crash the exporter on every scrape.
`NaN`/`Inf` values are *not* rejected by `MustNewConstMetric`, so degenerate values are a separate
concern (F-06).

**Fix**: (a) sanitise all `/proc`-derived label values (F-03); (b) use `NewConstMetric` and account the
error; (c) `defer recover()` at the top of `Collect()` incrementing `proc_scrape_panics_total`, so a
future defect degrades one scrape instead of the process.

---

### F-03 · `/proc`-derived label values are unsanitised · Critical (with F-02) · H

`command` (from `comm`), `full_path`, `user`, and `container_id` are inserted into labels verbatim.
Beyond the panic path (F-02), unbounded-length values and control characters inflate series size and can
produce unusable dashboard values. `comm` is already capped at 15 bytes by the kernel, but `full_path` is
not capped at all.

**Fix**: one `sanitizeLabel(s string, max int) string` used at every label construction site: replace
invalid UTF-8, strip ASCII control characters, truncate with an explicit marker.

---

### F-04 · CPU delta keyed by PID alone → PID-reuse corruption · Critical · H

**Where**: `collector/collector.go`, `prevTicks map[int]procTicks` (keyed by `int` PID).

**Fact**: Linux recycles PIDs. A new process at a reused PID has cumulative `utime+stime` starting near
zero, while the ledger holds the dead process's large accumulated value. Depending on sign handling the
new process reports a bogus negative-clamped or meaningless percentage; the rank list is then wrong.

**Verified available discriminator**: `procfs.ProcStat.Starttime` (field 22, clock ticks) exists in
v0.19.2, and `Proc.StartTime()` = `BootTime + Starttime/userHZ`. Two processes sharing a PID essentially
never share a start time.

**Fix**: `type processKey struct{ PID, Starttime uint64 }` for the ledger. Also gives cheap detection of
"first observation" (F-07 in story 2 / FR-007).

---

### F-05 · Guest time double-counted in the CPU denominator · High · H

**Fact** (verified in `procfs@v0.19.2/proc_stat.go`): `CPUTotal` is computed by `cpuTimes.Total()` which
already sums `Guest` and `GuestNice` into the aggregate, **and** `Guest`/`GuestNice` remain separately
populated. The collector builds its system-time delta from the aggregate while its process-side sum omits
guest fields, so on a host running VMs the denominator grows faster than the numerator and every
percentage is *understated* by roughly `guest/total`. Magnitude equals the guest share of CPU time — a
VM-heavy node with 30% guest time is off by ~30%.

Note the direction: the **denominator** is inflated, so reported CPU is too low. This is the opposite of
the naive reading, which is why it must be stated precisely.

**Fix**: compute the denominator from `User+Nice+System+Idle+IOWait+IRQ+SoftIRQ+Steal` (excluding
`Guest`/`GuestNice`) so it matches the numerator's definition. Table-test with synthetic `cpu` lines.

---

### F-06 · Fabricated denominator hides bad samples · High · H

When the system-time delta is `<= 0` (clock step, suspend/resume, `/proc/stat` anomaly) the code falls
back to `1`, turning an uncomputable sample into an enormous but plausible-looking percentage. Silent
data corruption at exactly the moment the host is behaving oddly — the worst time to lie.

**Fix**: skip CPU for the interval, increment an error/staleness counter, log rate-limited. Also reject
`NaN`/`Inf` results (verified: `MustNewConstMetric` does **not** reject them, so they must be filtered by
us).

---

### F-07 · `/health` is a constant; no probes anywhere · High · H

`main.go` serves a hard-coded `200 OK` for `/health`. `k8s-manifest.yaml` contains **zero** probe
stanzas (no `livenessProbe`, `readinessProbe`, or `startupProbe` — verified by reading the file). Because
`Collect()` replays the last snapshot, a wedged or dead collection loop keeps serving stale data with
fresh scrape timestamps: an infinite flat plateau that looks healthy.

**Fix**: `/healthz` (process responsive) and `/readyz` (fresh snapshot, low consecutive-failure count),
plus snapshot-age and last-success metrics; add all three probes to the manifest with a startup probe
sized for the first two collection passes.

---

### F-08 · `Collect()` replays stale snapshots invisibly · High · H

There is no sequence number or timestamp on the snapshot, and no metric exposing its age. An operator
cannot distinguish "host genuinely idle" from "exporter stopped collecting". This is the single biggest
observability gap for an unattended DaemonSet.

**Fix**: `Snapshot{ Samples, Sequence, CollectedAt }` published atomically;
`proc_exporter_snapshot_age_seconds` and `proc_exporter_last_scrape_success` exported.

---

### F-09 · Boolean env vars only accept the literal `"false"` · High · H

**Where**: `config/config.go` (~L63-70): `if v := os.Getenv("ENABLE_DISK_IO"); v == "false" { ... }`.

`"FALSE"`, `"0"`, `"no"`, `"off"`, `"False "` all leave the feature **enabled**. The shipped
`docker-compose.yml` sets `ENABLE_PORTS=false`, so operators habitually write booleans in this style
elsewhere and get the opposite of what they asked for — silently, and the wrong-way failure is the
expensive one (per-fd `readlink` storms inside the scrape path).

**Fix**: `strconv.ParseBool` with an explicit error naming the variable and value; empty = default.
Unparseable ⇒ exit non-zero (SC-008).

---

### F-10 · Compose `PROC_HOSTNAME=${HOSTNAME:-my-host}` collapses fleet series · High · H

`docker-compose.yml` sets the `hostname` label from the **invoking shell's** `$HOSTNAME`, not the host
running the container. On any machine where that variable is unset (non-interactive shells, CI, most
`sudo` invocations) every node reports `hostname="my-host"`, so Prometheus merges hundreds of nodes onto
one time series. The Kubernetes manifest does this correctly via
`fieldRef: spec.nodeName` — the Compose file is the outlier.

**Fix**: default to the container's own hostname at runtime (the exporter falls back to
`os.Hostname()`), and in Compose either drop the variable or document `--hostname`/"host" mode. Never
emit a literal placeholder.

---

### F-11 · Images are not reproducible; build context leaks · High · H

Verified in `Dockerfile` / `.dockerignore`:

- `FROM golang:1.24-alpine` — unpinned, and `go.mod` says `go 1.24.2`; no digest.
- No `-trimpath`, no `-ldflags "-s -w"`, no version stamp (so the running build is unknowable from
  `/metrics`).
- Final image is `:latest` with `imagePullPolicy: Always` in the manifest — directly violates the
  project constitution's Principle IV (Reproducible Builds); rollback is impossible.
- `.dockerignore` is 14 bytes and contains **only** `graphify-out/`, so `.git/` (full history),
  `main.go.bak`, dashboards, `specs/` and `.specify/` all enter the builder's build context and cache
  keys.
- No `HEALTHCHECK`, and the base image has no shell-friendly probe path once `scratch`-like hardening is
  applied.

**Fix**: pin builder + base by digest, `CGO_ENABLED=0`, `-trimpath`,
`-ldflags "-s -w -X main.version=$(VERSION) -X main.commit=$(GIT_HASH)"`, non-root user, `HEALTHCHECK`
that does not depend on `curl`/`wget` existing (self-exec subcommand, e.g. `proc-sentry -healthprobe`),
extended `.dockerignore`.

---

### F-12 · Manifest lacks probes, capabilities hygiene and tolerations · High · H

`hostPID: true` and the read-only `/proc` mount are correct, but there are no probes (F-07), no
`resources`, no `securityContext` beyond defaults, no `drop: [ALL]` before `SYS_PTRACE`, no
`runAsNonRoot`, no `readOnlyRootFilesystem`, no tolerations (so it will not cover `master`/
`control-plane` or `NotReady` nodes, contradicting the "monitor every node" intent), and `hostNetwork:
true` combined with an unauthenticated `/metrics` that exposes every process path and command line on the
node's routable interface.

**Fix**: add all of the above. Keep `hostNetwork` only if the scrape topology needs it — flagged as an
open question for the user; meanwhile document the exposure and recommend a NetworkPolicy / bind
restriction.

---

### F-13 · Expensive `/proc` work happens inside the scrape · High · M

`ResolvePortsSafely` is called from `Collect()` for every winner. It calls `FileDescriptorTargets()`,
which is a `readdir` of `/proc/<pid>/fd` **plus one `readlink` per descriptor**, for up to `4 × TOP_N`
(default `4 × 40 = 160`) processes per scrape. On a host with processes holding tens of thousands of
descriptors this dominates scrape latency and violates the README's "instant responses regardless of
process count" claim. `Executable()` (a `readlink` of `/proc/<pid>/exe`, needs `SYS_PTRACE`) and
`Cgroups()` are read for **every** process each interval even though they become labels only for the ≤160
winners.

Confidence **M** rather than **H**: the call graph is verified; the latency number needs the fixture
benchmark in Phase 3 to quantify before/after.

**Fix**: move all `/proc` reads to the collection pass (FR-015), resolve expensive attributes only for
emit candidates (FR-016), under a wall-clock budget with graceful omission.

---

### F-14 · Volatile attributes in the label set cause series churn · High · H

Labels: `{pid,user,command,runtime,rank,hostname,container_id,ports,full_path}`. `rank` changes whenever
the ordering shifts, so a long-lived process creates a brand-new series almost every scrape; `ports`
changes whenever the process opens another listener. This is exactly the cardinality explosion the README
says the Top-N design avoids. Removing them by default would break both shipped dashboards, hence the
opt-in `METRIC_SCHEMA=v2` (D-06).

---

### F-15 · Cumulative disk counters exported as gauges · Medium · H

`disk_read_bytes_total` / `disk_write_bytes_total` values come from `/proc/<pid>/io`, which is monotonic
since process start, but are emitted with `prometheus.GaugeValue`. `rate()`/`increase()` on a gauge is
semantically wrong and `increase()` on a process-restart reset produces nonsense; meanwhile the
`_total` suffix with gauge type is rejected by `promtool check metrics` conventions.

**Fix**: emit as `CounterValue`. Under `METRIC_SCHEMA=v2`, rename to `_bytes_total` with correct type;
under v1 keep names (dashboards) but switch the type, documenting the change.

---

### F-16 · `proc_processes_scraped_total` is a gauge with a counter name; `runtime` label is fake · Medium · H

The metric is a `GaugeVec` (it goes down when process count drops) but its name ends in `_total`, which
by convention means a monotonically increasing counter. Its `runtime` label is hard-coded to `"host"`, so
the documented container-runtime breakdown has never existed.

**Fix**: introduce `proc_processes_scraped` (gauge) with real per-runtime counts from cgroup
classification; keep the old name as a deprecated alias under v1 for one release.

---

### F-17 · `ReadProcess` is all-or-nothing · Medium · H

If `Stat()` **or** `NewStatus()` fails, the whole process is dropped, and per-process errors are counted
but not classified. Zomb/zapping processes routinely fail one of these reads; a host under memory pressure
can therefore lose precisely the memory-hungry processes from the Top-MEM list.

**Fix**: tolerate partial reads — keep the process if at least one of `stat`/`status` succeeded, with
explicit zero-value semantics for whatever is missing; classify error kinds and log them rate-limited.

---

### F-18 · `/etc/passwd` is read once, path hard-coded · Medium · H

`internal/usermap.go` caches the map at startup from a path hard-coded in `main.go`. Users created after
startup (very common on long-lived nodes and in containers) resolve to nothing or wrong names forever.
On containerised hosts `/etc/passwd` is often near-empty, so most UIDs never resolve at all.

**Fix**: configurable path, mtime-based reload, numeric-UID fallback that always produces a value.

---

### F-19 · No log throttling · Medium · H

Per-process failures are logged per process per interval. On a 10,000-process host with a systemic
permission problem this is ~10,000 lines per 5 s interval — the log becomes the outage.

**Fix**: per-class rate limiter (log first occurrence, then every Nth) plus aggregated counts in metrics.

---

### F-20 · Zero coverage on every risky path · High · H

`Collect`, `collect`, `collectSafe`, `Run`, `ReadProcess`, `ResolvePortsSafely`, `main.go`: no tests
exist (verified by listing `*_test.go`: only `collector/topn_test.go`, `config/config_test.go`,
`container/detect_test.go`). `cmd/test-accuracy/main.go` is **not** a test — it dials a hard-coded
`localhost:9105`, sleeps 12 s, asserts a 46–55% band, uses deprecated `ioutil.ReadAll`, has no build tag,
and is compiled by `go build ./...`.

**Unblocker (probe-verified, H)**: `procfs.NewFS(anyPath)` parses a synthetic tree on **Windows** —
`FS.Stat()`, `AllProcs()`, per-PID `NewStatus`, `IO()`, `Comm()`, `Cgroups()`, and per-PID `NetTCP()` all
returned correct values from hand-written fixtures. Two gotchas that cost probe iterations and must be
encoded in the fixture helper:

- `/proc/<pid>/status` uses **`Uid:`/`Gid:`** (lowercase `id`); `UID:` silently parses as zeros.
- `/proc/<pid>/stat` must have a realistic **52 fields**; a short line makes `Proc.Stat()` return `EOF`
  with an empty `Comm`, so the process is silently skipped. With 52 fields, `CPUTime()` returned the
  expected `0.5000` for `utime=42, stime=8` (i.e. `(42+8)/userHZ`, `userHZ=100`).

Only `Executable()` and `FileDescriptorTargets()` require real Linux `/proc` (`os.Symlink` is unavailable
to unprivileged users on Windows: "A required privilege is not held by the client"), so exactly those two
get `runtime.GOOS == "linux"`-gated tests.

---

### F-21 · No CI at all · High · H

No `.github/` directory exists. Consequences: no `-race` (and it *cannot* run on the team's Windows dev
host — verified: `-race requires cgo`, the CGO free-threaded runtime does not support it), no formatting or
vet gate, no cross-build check, no vulnerability scan, no image build verification. Constitution
Principle II (Test-Backed Changes) is unenforceable without it.

---

### F-22 · Documentation and dashboards have drifted from the code · Medium · H

- `PERFORMANCE.md` states `TOP_N` default 50; `config.go` default is 40. `DEPLOYMENT.md`'s Compose sample
  sets `TOP_N=50`.
- README says `ENABLE_PORTS` defaults to `true`; the shipped Compose file defaults it to `false`.
- Two Grafana files diverge: `grafana_dashboard.json` references 7 metrics including
  `proc_scrape_duration_seconds_sum/_count`; `Proc-Sentry Dashboard-1769505180289.json` references 4.
  Neither references `proc_scrape_errors_total` or `proc_scrape_panics_total`. They are drifting copies,
  not duplicates (different UIDs/hashes).
- README and `DEPLOYMENT.md` recommend `apparmor=unconfined` and `sudo ./proc-sentry`, which weakens the
  host; the apparmor note should be narrowed to the ptrace/Yama case with the `SYS_PTRACE` alternative.
- Legacy `ATOP_` env names still appear in docs.

**Fix**: one contract file (D-09), one dashboard, docs generated-and-checked against `config.go`.

---

### F-23 · Dead and generated artifacts tracked in git · Medium · H

`main.go.bak` (13,331 bytes) is a tracked, dead monolithic predecessor (still uses `ioutil`); it is the
single largest source of confusion for new readers and for automated tooling. `graphify-out/` is generated
and correctly ignored, but `.dockerignore` does not exclude it along with the rest.

---

### F-24 · No license file despite MIT being declared · Medium · H

README declares MIT; there is no `LICENSE` file. For an Apache-2.0-adjacent dependency tree and a
publicly pulled image this is a compliance gap, and it blocks packaging by downstream distros.

---

## Part 2 — Decisions

### D-01 · Fix the race structurally, not with a mutex

**Decision**: the scrape path becomes read-only; port resolution moves to the collection pass, and
`Collect()` never writes to a snapshot-owned struct.
**Rationale**: a mutex around `p.Ports` would still serialise scrapes against collection, keeps the
scrape path doing `/proc` work (F-13), and leaves the ownership bug in place to recur. Single-writer +
immutable published snapshot removes the whole class.
**Alternatives rejected**: (a) `sync.Mutex` on `Process` — hides rather than fixes; (b) deep-copy the
whole snapshot per scrape — allocates O(processes) per scrape; (c) copy-on-write only the winners — kept
as the fallback if moving resolution into the pass proves too expensive for the emit-candidate set.

### D-02 · Both sanitise *and* recover

**Decision**: sanitise all `/proc`-derived label values **and** keep a `recover()` in `Collect()`.
**Rationale**: sanitisation removes the known trigger (invalid UTF-8 from `comm`/`exe`); `recover()` is
the backstop for the next unknown trigger. Since `client_golang@v1.23.2` `collectWorker` and
`promhttp` `HandlerOpts` offer no recovery hook (verified, F-02), the exporter must own it.
**Alternatives rejected**: recover-only (masks data-quality bugs and produces silently missing series);
sanitise-only (leaves the exporter one future `MustNewConstMetric` away from a crash); upgrading
`client_golang` for a hypothetical `RecoverPanic` (field does not exist in the vendored version).

### D-03 · Process identity is `(PID, Starttime)`

**Decision**: ledger key `processKey{PID uint64; Starttime uint64}` using `procfs.ProcStat.Starttime`
(field 22, clock ticks).
**Rationale**: verified present in `procfs@v0.19.2`; `Proc.StartTime()` = `BootTime + Starttime/userHZ`
confirms the units. Two processes sharing a PID essentially never share a start time, and the cost is one
extra `uint64` per ledger entry.
**Alternatives rejected**: compare `CreateTime()` wall-clock (needs boot time per pass, and float rounding
near PID-reuse boundaries); include `comm` in the key (names are not unique and can be changed by the
process itself); ignore the problem and clamp negative deltas (still silently wrong for the new process).

### D-04 · Denominator excludes guest time

**Decision**: system delta = `User+Nice+System+Idle+IOWait+IRQ+SoftIRQ+Steal`, deliberately omitting
`Guest`/`GuestNice`.
**Rationale**: `CPUTotal` in `procfs@v0.19.2` already folds guest into the aggregate while the collector's
per-process sum excludes it (F-05); omitting guest from the denominator makes numerator and denominator
describe the same accounting, matching `top`'s per-core percentage.
**Alternatives rejected**: add guest to the numerator (double-counts, since guest time is already charged
to the VM's own `utime` by the kernel); keep `CPUTotal` (understates CPU on VM hosts by the guest share).

### D-05 · Withhold rather than fabricate on bad deltas

**Decision**: non-positive system delta or non-finite result ⇒ emit nothing for that interval, bump an
error counter, log rate-limited.
**Rationale**: substituting `1` (current behaviour) produces a large plausible number exactly when the
host is misbehaving. Absence is alertable; a lie is not.
**Alternatives rejected**: clamp to 0 (looks like an idle process); carry the previous value forward
(hides the gap and breaks `rate()`-style reasoning).

### D-06 · Metric changes are opt-in via `METRIC_SCHEMA=v2`; default stays byte-compatible

**Decision**: v1 remains the default and keeps today's names and labels. v2 (one env var) removes
`rank`/`ports`/`full_path` from the top-N labels, moves volatile attributes to an info-style metric, and
fixes the counter/gauge typings.
**Rationale**: the user was unavailable to answer the breaking-change question, so the reversible option
was chosen. Existing dashboards keep working for every current user; the corrected model is available and
testable now. Dashboards get a v2 variant before v1 is ever deprecated.
**Alternatives rejected**: fix labels in place (breaks running dashboards silently for all users); never
fix (accepts unbounded series churn, contradicting the project's own cardinality goal).
**Reversibility**: single flag, single code path for label assembly, contract documents both shapes.

### D-07 · Injectable `procSource` seam over `procfs`

**Decision**: a 2-method interface (`FS()`, `AllProcs()`) with a real implementation wrapping
`procfs.NewFS(cfg.ProcFSPath)` and a fixture implementation in tests.
**Rationale**: verified that `procfs` parses synthetic trees on Windows, including per-PID `NetTCP`, so
`collect()`, `ReadProcess`, port parsing and CPU maths all become testable with no new dependency and no
global state (F-20).
**Alternatives rejected**: integration tests against real `/proc` (non-deterministic, Linux-only, cannot
express PID reuse / invalid UTF-8 / zero-delta); a full `ProcessReader` interface mocking every `procfs`
call (large surface, drifts from `procfs`'s API); build-tagged test files (cannot run on the dev host).

### D-08 · `/healthz` and `/readyz` are separate, and liveness is loop-driven

**Decision**: `/healthz` = HTTP server responsive; `/readyz` = snapshot age ≤ `3 × SCRAPE_INTERVAL` **and**
consecutive collection failures below threshold; the collection loop itself owns the failure counter that
liveness consumes.
**Rationale**: conflating them means a wedged loop takes the pod out of rotation instead of restarting it
— which is the wrong remedy for a loop that needs a restart. A startup probe covers the first two passes
(the first pass establishes the CPU baseline and legitimately emits no CPU values).
**Alternatives rejected**: a single combined endpoint; liveness based on HTTP reachability only (exactly
today's no-op); readiness only (a wedged loop never recovers).

### D-09 · One contract file, dashboards and docs derive from it

**Decision**: `contracts/metrics.md` defines every name, type, labels, help text and cardinality formula;
a test asserts the exporter emits nothing that is not in it; docs' configuration tables are checked
against `config.go`; the duplicate dashboard is deleted in favour of one canonical file.
**Rationale**: F-22's drift is structural — three documents each restating the same facts with nothing
checking agreement. Also satisfies constitution Principle V (Observability & Benchmarking by Default).
**Alternatives rejected**: keep prose in sync by discipline (already failed twice); generate dashboards
from Go code (over-engineering for two dashboards).

### D-10 · CI on Linux for the real gate; Windows/macOS for build-only

**Decision**: `ubuntu-latest` runs `go test -race -cover ./...`, `gofmt`, `go vet`, `golangci-lint`,
`govulncheck`, contract/doc checks and a build-only image job; a matrix job builds `linux/amd64`,
`linux/arm64`, `windows/amd64`, `darwin/arm64`.
**Rationale**: `-race` is unavailable on the Windows dev host (verified) and `/proc` semantics are
Linux-only; cross-build jobs still catch platform-specific breakage. Under 6 minutes total (SC-010).
**Alternatives rejected**: Windows-only CI (cannot detect the race this plan exists to fix); self-hosted
Linux runners (extra operational burden for no benefit); skipping `-race` (defeats FR-001/SC-001).

---

## Part 3 — Environment Facts (verified, non-obvious)

| Fact | Evidence |
|------|----------|
| `go test -race` cannot run on this Windows dev host | `go test -race ./...` → "-race requires cgo; enable cgo by setting CGO_ENABLED=1"; with CGO on: "-race is not supported on windows/amd64 free-threaded runtime" |
| `GOOS=linux go test ./...` compiles but cannot execute here | builds, then `%1 is not a valid Win32 application` |
| `procfs.NewFS` accepts arbitrary directories on non-Linux | `isRealProc` returns `true` unconditionally in `fs_statfs_notype.go`; `FS.AllProcs()` just lists numeric directory names |
| `CPUTime()` is in **seconds** | `proc_stat.go`: `(UTime+STime)/userHZ`, `userHZ = 100` |
| `Starttime` is field 22, clock ticks, and exposed | `proc_stat.go` struct + `StartTime()` = `BootTime + Starttime/userHZ` |
| `MustNewConstMetric` rejects non-UTF-8 label values, not NaN/Inf | `labels.go:166-184`, `value.go:105-133` |
| No panic recovery in `collectWorker` or `promhttp` v1.23.2 | `registry.go:454-464`; `promhttp.HandlerOpts` has no `RecoverPanic`; `ErrorHandling` default `HTTPErrorOnError` (http.go:337) |
| `os.Symlink` unavailable to unprivileged Windows users | probe: "A required privilege is not held by the client" → `Executable()`/`FileDescriptorTargets()` need Linux-gated tests |
| Fixture `/proc` needs `Uid:` not `UID:` | probe: `UID:` produced `UIDs=[0 0 0 0]` |
| Fixture `stat` needs ~52 fields | short line → `Proc.Stat()` returns `EOF` with empty `Comm`; 52 fields → `CPUTime=0.5000` as expected |
| `NewFS(root/<pid>).NetTCP()` reads the per-process net view | probe returned `port=8081 st=10 inode=98765` from a fixture — confirms the existing ports design is sound and testable |

## Part 4 — Disproved Claims

Recorded so they are not re-shipped as "fixes". All came from audit passes treated as leads.

| Claim | Reality (verified) |
|-------|--------------------|
| "`prevTicks` grows unboundedly — a leak" | **False.** The map is *replaced* each pass with the current process set; it is bounded by live process count. No leak. |
| "`ResolvePortsSafely` reads the host network namespace, so ports are wrong for containers" | **False.** It builds `procfs.NewFS(root/<pid>)` and reads that PID's own `net/tcp`, which is the correct per-process netns trick. Verified working against a fixture. |
| "Dockerfile is already digest-pinned" | **False.** `FROM golang:1.24-alpine` — no digest, no `@sha256:`. |
| "Dockerfile runs as `USER root`" | The instruction is absent, not present as `root`; the practical effect (running as root) is real, but the finding must be described accurately to be fixed correctly. |
| "Compose is missing `restart` policy and volume mounts" | **False.** Both are present in the shipped file. The real Compose defects are `PROC_HOSTNAME` collapse (F-10), missing healthcheck/resource limits, and a default that contradicts the README. |
| "k8s manifest is missing `hostPID`" | **False.** `hostPID: true` and the read-only `/proc` mount are both correct; the real gaps are probes, resources, capabilities and tolerations. |
| "Guest time causes CPU to be *overstated*" | **Reversed.** The guest-inflated denominator makes CPU *understated* (F-05). |
| "`Describe()` is missing self-metrics — a registration bug" | Partly mis-stated: `Describe()` omits `ScrapeDuration`/`Errors`/`Panics`, which is true, but they do not fail registration because `main.go` registers them separately. The real defect is the split ownership: self-metrics bypass the collector's `Describe`, so consistency checking is weakened. Fix by registering them through the collector. |
| "`ScrapeDuration` is a `Histogram` field — fine" | It is declared `*prometheus.Histogram` (pointer to an interface), which is almost certainly unintended; harmless today but should be a plain `prometheus.Histogram` (`*float64`-style observer values are unaffected). |
| "`len(stat.CPU)` includes the aggregate `cpu` line, so a 4-core fixture yields 5" | **False** — measured against `procfs@v0.19.2`: `CPU` is indexed by processor, so `cpu` + `cpu0..cpu3` gives `len(CPU) == 4`. The aggregate lives in `CPUTotal`. This mattered because `numCPUs = len(stat.CPU)` is the CPU-percentage scale factor, and every percentage test depends on it. |
| "A fixture `/proc/<pid>/stat` may be abbreviated" | **False.** `procfs` returns `EOF` for a short line, `Comm` comes back empty, and the process silently disappears from `AllProcs()` results. Fixtures must write the full 52 fields. Likewise `/proc/<pid>/status` needs `Uid:`/`Gid:` — `UID:` parses as zeros — and the root `stat` must contain `btime`. |
| "`proc_scrape_errors_total` as a `CounterVec` is drop-in compatible" | **Not quite.** HEAD used a plain `Counter`, which always emits a `0` series. A `CounterVec` emits *nothing* until first incremented, so `absent(proc_scrape_errors_total)` alerts fired on healthy exporters. Fixed by pre-seeding every known `stage`/`where` value at `0` in the constructor, guarded by `TestSchemaV1LabelSetsUnchanged`. |

## Part 5 — Open Questions for the Stakeholder

Answered provisionally so work could proceed; each is reversible.

1. **Breaking metric change?** Provisional: no — opt-in `METRIC_SCHEMA=v2` (D-06).
2. **Keep `rank`, `ports`, `full_path` labels?** Provisional: yes in v1, removed in v2.
3. **Is `hostNetwork: true` required by your scrape topology?** Provisional: kept as-is, exposure
   documented, NetworkPolicy guidance added. If not required, removing it is strictly safer.
4. **Image registry and tag strategy.** Provisional: ghcr.io with immutable `vX.Y.Z` + `sha-<git>` tags,
   digests pinned in the manifest.
5. **Minimum supported Kubernetes version** (affects probe and `securityContext` fields) — provisional:
   1.25+, which supports everything used here.
6. **Do you want systemd/bare-metal as a first-class target?** Provisional: documentation only.

### Review findings that did **not** reproduce

A read-only review agent flagged the following as production bugs. Each was checked against the code
and a test, and none held:

| Claim | What the code actually does |
|-------|-----------------------------|
| `/readyz` reports ready when the loop is wedged, because readiness reads `lastSuccessAt` which is never aged | `Health()` computes `SnapshotAge` from `snapshot.CollectedAt`, not from `lastSuccessAt`. `lastSuccessAt` is only used for the `proc_exporter_last_scrape_success` gauge. Covered by `TestProbeEndpointsSemantics`, which ages the snapshot and asserts `/readyz` returns 503 while `/healthz` stays 200. |
| Ledger can grow unboundedly for long-lived processes | `collect()` builds a fresh `newLedger` every pass and assigns it to `c.ledger`; entries for dead PIDs are dropped, matching the disproved leak claim above. |
| `resolveAttributes` measures its deadline from the wrong instant so a tiny budget resolves everything | The deadline is computed by the caller as `time.Now().Add(cfg.PortResolveBudget)` immediately before the call, and checked with `time.Now().Before(deadline)` before each process. A `time.Nanosecond` budget therefore resolves (almost) nothing; asserted by `TestResolveAttributesHonoursExpiredBudget` (Linux-gated). |
| `sanitizeLabel` can exceed `max` because normalisation grows the string | Normalisation runs **before** truncation, and `truncateBytes` is applied to the normalised result, so the cap is strict. `TestSanitizeLabel` asserts `len(got) <= max` for every case, including invalid-UTF-8 input that expands. |

The lesson recorded here is that agent-reported defects are leads, not findings: three of the four
would have produced real regressions if "fixed" as suggested, and the fourth fix is already in the
code. Two genuine problems the review surfaced indirectly were real and are fixed: the
`proc_scrape_errors_total` `CounterVec` emitting nothing at zero, and the probe handlers living in
`main.go` where no test could reach them (now `collector.ProbeHandler`, plus the removal of a
double `Health()` read that could mix two passes in one response).

### Review findings that **were** genuine (second review round)

A later review round flagged four more defects. Unlike the table above, all four reproduced, and each
is now fixed with a mutation-tested regression test — meaning the test was confirmed to fail when the
fix was reverted.

| # | Claim | Verdict and fix |
|---|-------|-----------------|
| 1 | The port-resolution budget bounds *time* but not *work*: the `/proc/<pid>/fd` walk inside one process is unbounded, so one process with a hundred thousand fds blows the budget after the check has already passed | **Real.** `ResolvePorts` now takes a `context.Context` and checks cancellation every `fdPollInterval` (256) fds and before each net-table read, so the budget bounds the walk itself, not just its entry. `TestResolvePortsStoppedByCancelledContext` (Linux-gated). |
| 2 | "Omitted ports" and "no listeners" are the same value, and the error counter is edge-triggered so a persistently over-budget exporter counts the problem once | **Real, both halves.** Unknown ports now report the sentinel `ports="?"`, distinct from `""` (no listeners / not permitted), which matters because `ports` is part of v1 series identity — collapsing them re-identifies a listening process and splits its series. The counter is incremented by `skipped` every over-budget pass, while the *log* line stays edge-triggered so recovery still logs once. `TestPortResolutionBudgetOmitsAttributes`, `TestPortResolveCounterFiresEveryOverBudgetPass`. |
| 3 | A pass that *blocks* is never counted as a failure, so `/healthz` returns 200 forever and a wedged loop is never restarted | **Real, and the most serious of the four.** A blocked pass cannot increment anything, so liveness now derives a stall from a heartbeat stamped *before* each pass: `markLoopIteration()` in `Run()`, `LoopStalled` computed at observation time, exported as `proc_exporter_loop_stalled` / `proc_exporter_loop_heartbeat_seconds`, configured by `LIVENESS_STALL_TIMEOUT` (`0` → `10 x SCRAPE_INTERVAL`). `TestWedgedLoopBecomesUnlive` fails in ~5s with the fix reverted; `TestSlowButProgressingLoopStaysLive` pins the other direction. |
| 4 | The `unknownStarttime` guard in `collect()` is dead code — nothing ever sets it | **Real.** `ReadProcess` left `p.Key` unset when `/proc/<pid>/stat` was unreadable, so every stat-less process collapsed onto the single ledger key `{PID: 0, Starttime: 0}`. The impact was latent rather than wrong numbers (a zero key never matches a real process, so the effect was one wasted shared entry), but the guard the ledger relied on did not exist. `ReadProcess` now sets `Key{PID: pid, Starttime: unknownStarttime}`. `TestStatlessProcessNeverEntersLedger` pins both key fields; `TestStatRecoveryWithholdsOneInterval` pins the honest recovery semantics (exactly one interval withheld, then CPU resumes). |

Fixing #3 surfaced a **latent pre-existing bug**: `Describe()` never forwarded the self-monitoring
descriptors, which `prometheus.NewPedanticRegistry` rejects. It was invisible because the self-metrics
were registered separately in `main.go`, and only the two new gauges made the tests notice. They are
now described and collected by the collector.

Separately, a non-root exporter (EPERM on every `/proc/<pid>/fd`) and a process that vanishes mid-pass
(ENOENT) are now classified as *not* errors in `ports.go`. Without that, the documented
`rate(proc_scrape_errors_total{stage="port_resolve"}[5m]) > 0` alert fired permanently on every
healthy non-root exporter, which is how alerts get ignored.
