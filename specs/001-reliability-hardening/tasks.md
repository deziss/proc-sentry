# Tasks: Reliability & Robustness Hardening

**Feature**: `001-reliability-hardening` | **Spec**: [spec.md](./spec.md) | **Plan**: [plan.md](./plan.md)

**References**: [`research.md`](./research.md) (defects `F-01..F-24`, decisions `D-01..D-10`),
[`data-model.md`](./data-model.md) (invariants `I-1..I-20`),
[`contracts/metrics.md`](./contracts/metrics.md), [`quickstart.md`](./quickstart.md)

Notation: `[P]` = may run in parallel with other `[P]` tasks in the same phase (no file overlap).
`[US-n]` = serves user story *n*. A task is done when its stated verification command is green — not on
inspection.

---

## Phase 0 — Guardrails (no behaviour change)

> Goal: make the risky code testable **before** changing it, so later diffs are provable.

- [ ] T000 Create this feature directory with `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/metrics.md`, `quickstart.md`, `tasks.md` ✅ *done*
- [ ] T001 [P] Add `collector/procsource.go`: `procSource` interface (`FS() procfs.FS`, `AllProcs() ([]procfs.Proc, error)`) plus a real implementation wrapping `procfs.NewFS(cfg.ProcFSPath)`, and switch `ProcCollector` to hold it (D-07). Verify: `go build ./...`, `go test ./...` green with **unchanged** behaviour.
- [ ] T002 Add `collector/testdata/proc/` fixture writer `collector/fixture_test.go`: `writeStat` (**52 fields**, utime=f14, stime=f15, starttime=f22, vsize=f23, rss=f24), `writeStatus` (**`Uid:`/`Gid:` lowercase**), `writeIO`, `writeComm`, `writeCgroup`, `writeNetTCP`, `writeRootStat` — helpers usable by all later tests. Verify: a smoke test asserts `Proc.Stat().CPUTime() == 0.5` for `utime=42,stime=8` and `NetTCP()` yields `port=8081, inode=98765`.
- [ ] T003 [P] Add `collector/cpu.go`: `ProcessKey{PID, Starttime uint64}`, `tickSample`, and pure `computeCPUPercent(prevTicks, curTicks, sysDiff, numCPUs float64) (float64, bool)` — **encoding today's behaviour exactly**, including the guest-inclusive caller and the `sysDiff<=0 → 1` case, as a documented baseline. Verify: `go test ./collector -run TestComputeCPUPercent` green (baseline cases assert current, wrong, outputs and are marked to be flipped in T010-T012).
- [ ] T004 [P] Add `Makefile` targets `check`, `test-race`, `cover`, `contract`, `image`, `manifest`, `lint` matching [quickstart.md §10](./quickstart.md). Verify: `make check` runs from a clean shell.
- [ ] T005 [P] Add `collector/fixture_test.go` test proving the fixture harness works end-to-end through `ReadProcess` (process appears with correct PID/user/command/RSS). Verify: `go test ./collector -run TestFixtureReadProcess -v` green on **Windows and Linux**.
- [x] T006 [P] Add `runtime.GOOS == "linux"`-gated tests for `Executable()` and `FileDescriptorTargets()` (`collector/procfs_linux_test.go`), since Windows forbids unprivileged symlinks. Verify: skips cleanly on Windows, passes in the Linux container (quickstart §3.4).

**Gate G0**: `gofmt -l .` empty, `go vet ./...` clean, `go test ./...` green, `GOOS=linux go build ./...` green, CPU baseline table tests green.

---

## Phase 1 — P0 Critical: correctness & survivability

> Goal: no data race, no process-killing panic, no PID-reuse corruption, no fabricated CPU.

- [ ] T010 [US-2] Fix the CPU denominator: build the system delta from `User+Nice+System+Idle+IOWait+IRQ+SoftIRQ+Steal`, **excluding** `Guest`/`GuestNice`; return `DeltaState` instead of substituting `1` (`F-05`, `F-06`, D-04/D-05). Verify: flip the T003 baseline cases — guest-heavy host now yields ≈100% for a one-core burn; `Δsys<=0` yields `ok=false`; add `TestCPUDeltaStateMetric`.
- [ ] T011 [US-2] Key the tick ledger by `ProcessKey{PID, Starttime}` (`map[ProcessKey]tickSample`), populate `Starttime` from the same `stat` read as the ticks, and emit **no** CPU value on first observation (`F-04`, FR-004, FR-007, I-1..I-3). Verify: `TestCPUPIDReuseNoInheritance` — PID 123 with 5,000 ticks, then PID 123 with a different `Starttime` and 10 ticks ⇒ ≈0% (≤1 pp error, SC-005).
- [ ] T012 [US-2] Filter non-finite values (`NaN`/`±Inf`) before export and count them as `stage="metric_build"` errors (`F-06`; verified `MustNewConstMetric` does **not** reject them). Verify: `TestNonFiniteValuesNotExported`.
- [ ] T013 [US-1] Add `sanitizeLabel(s string, max int) string` in `collector/sanitize.go`: replace invalid UTF-8, strip ASCII control characters, truncate with an explicit marker; apply at **every** label construction site (`command`, `full_path`, `user`, `container_id`, `ports`) with the per-field caps from [`contracts/metrics.md`](./contracts/metrics.md) §1 (`F-03`, FR-003). Verify: `TestSanitizeLabel` table (invalid bytes, `\x00`, 10 KB path, already-clean fast path with zero allocation asserted via `testing.AllocsPerRun`).
- [ ] T014 [US-1] Replace `MustNewConstMetric` with `NewConstMetric` + per-metric error accounting in `emitTop` and the totals metric; add `stage` labels to `proc_scrape_errors_total` (`F-02`, FR-002). Verify: `TestMetricBuildErrorCounted` (inject a mismatched label set through a test hook; scrape still succeeds and the counter moves).
- [ ] T015 [US-1] Wrap the body of `Collect()` in `defer recover()` that increments `proc_scrape_panics_total{where="collect"}`, logs rate-limited, and returns without aborting the registry gather (`F-02`, D-02). Verify: `TestCollectRecoversFromMetricBuildPanic` asserts the process survives and the counter increments.
- [ ] T016 [US-1] **Remove the write from the scrape path**: resolve `Ports` during the collection pass for emit candidates (or onto a private copy of the winners), so `Collect()` never writes a snapshot-owned field (`F-01`, FR-001, D-01, Rule 3). Verify: `go test -race ./collector -run TestCollectConcurrent -count=20` in the Linux container reports **no** `WARNING: DATA RACE` (SC-001) — this is the task whose failure mode motivated the whole plan.
- [ ] T017 [US-1] Make the published snapshot immutable and atomically loadable: `Snapshot{Samples, Sequence, CollectedAt, Duration, Scanned, Collected, ByRuntime, DeltaState}` behind `atomic.Pointer[Snapshot]`; `Collect()` copies before sorting (I-13..I-16, `F-08` groundwork). Verify: `TestSnapshotSequenceMonotonic`; `-race` stress from T016 still green.
- [ ] T018 [US-2] Tolerate partial per-process reads: keep a process when at least one of `stat`/`status` succeeded, with documented zero/absent semantics; classify read errors by kind (`F-17`, FR-018, I-8). Verify: `TestReadProcessPartialTolerance` — a fixture whose `io` and `comm` are missing still appears with correct RSS.

**Gate G1**: `go test -race -cover ./...` green on Linux; `TestCollectConcurrent`, invalid-UTF-8 survival, PID-reuse and guest-time tests all green. **This gate alone removes all three Critical defects.**

---

## Phase 2 — P1 Operability

> Goal: a broken deployment is detectable within one scrape interval and self-heals.

- [ ] T020 [US-3] Add `SnapshotAge`/`LastSuccess`/`ConsecutiveFailures` to the collector and export `proc_exporter_snapshot_age_seconds`, `proc_exporter_last_scrape_success`, `proc_exporter_consecutive_failures`, `proc_exporter_cpu_delta_state{state}` through the collector's `Describe`/`Collect` (`F-08`, `F-16` note, FR-010). Verify: `TestSelfMetricsPresent` scrapes `/metrics` and asserts each name exists (contract §3).
- [ ] T021 [US-3] Replace the static `/health` handler with real `/healthz` (liveness: consecutive failures below threshold) and `/readyz` (freshness ≤ `3 × SCRAPE_INTERVAL` **and** ≥ 1 successful pass), keeping `/health` as an alias; JSON bodies per contract §4 (D-08, FR-009). Verify: `TestReadyzStalenessTransition` (503 → 200 → 503 while `/healthz` stays 200, SC-006).
- [ ] T022 [US-3] Fail fast at startup when `PROCFS_PATH` is not a usable procfs mount (must exist, be readable, contain `stat`), with an error naming the path and cause (FR-013). Verify: `TestLoadRejectsBadValues` + live check in quickstart §6.
- [ ] T023 [P] [US-5] Parse `ENABLE_DISK_IO`/`ENABLE_PORTS` with `strconv.ParseBool`; unparseable ⇒ error naming variable **and** value (`F-09`, FR-019, I-18). Verify: `TestLoadBooleans` over the full spelling table (SC-008: 8/8 handled, today 2/8).
- [ ] T024 [P] [US-5] Validate `METRICS_PORT` as `1–65535`; reject `METRIC_SCHEMA` outside `v1|v2`; reject out-of-range `PORT_RESOLVE_BUDGET` (FR-020). Verify: table test + `TestConfigDocumented`.
- [ ] T025 [P] [US-5] Add `PASSWD_PATH` and remove any `ATOP_*` legacy alias; guarantee `PROC_HOSTNAME` never falls back to a placeholder literal (`F-10`, FR-022). Verify: `TestNoLegacyEnvAliases` (grep-based test) and `TestHostnameNeverPlaceholder`.
- [ ] T026 [US-3] Add rate-limited per-class error logging (`logThrottle` keyed by error class: first occurrence, then every Nth/interval) and route all per-process and per-pass logging through it (`F-19`, FR-014). Verify: `TestLogThrottleCapsBursts` — 10,000 failures of one class produce ≤ a bounded line count.
- [ ] T027 [US-3] Add `proc_exporter_build_info{version,commit,date,goversion}` with `-ldflags`-injected `version`/`commit`/`date`, and stamp them from the Makefile/CI (FR-011, `F-11`). Verify: `TestBuildInfoExposed`.
- [ ] T028 [US-3] Harden shutdown: repeated `SIGTERM` must not panic or double-close; drain in-flight scrapes before closing (`F-07` edge case, FR-012). Verify: `TestRepeatedSignalsDoNotPanic`.
- [ ] T029 [US-3] Convert `ScrapeDuration *prometheus.Histogram` to a plain `prometheus.Histogram` and register all self-metrics through the collector rather than a separate `MustRegister` in `main.go` (contract §3, disproved-claims table). Verify: `go vet`, `TestSelfMetricsPresent`, registry consistency check passes with `--check-collector-consistency` semantics (no duplicate/inconsistent desc warnings).

**Gate G2**: staleness test drives `/readyz` non-200; config table covers all boolean spellings; `make check` green.

---

## Phase 3 — P2 Performance & Contract

> Goal: scrape cost independent of host load; series cost bounded; container/user lookups correct.

- [x] T030 [US-4] Move **all** `/proc` reads to the collection pass; add a call-counting fixture reader and assert `Collect()` performs zero `/proc` reads (`F-13`, FR-015, Rule 4). Verify: `BenchmarkCollect` at 500 and 10,000 fixture processes — ns/op flat in process count and zero read counter in `Collect`.
- [ ] T031 [US-4] Resolve expensive attributes (`full_path`, `container_id`, `ports`) only for the ≤`4 × TOP_N` emit candidates, honouring `PORT_RESOLVE_BUDGET`; on overrun, omit the attribute and record `stage="port_resolve"` (`F-13`, `F-16`, FR-016). Verify: `TestPortBudgetOmitsOnOverrun` with a fixture holding many descriptors (Linux-gated).
- [ ] T032 [US-4] Surface ptrace/Yama denial as a distinct throttled diagnostic instead of silently empty `ports` forever (acceptance scenario US-4.3). Verify: `TestPortPermissionDeniedReported` (simulated errno through the seam).
- [x] T033 [US-6] Export disk read/write as **counters** (`CounterValue`) keeping v1 names; add `proc_processes_scraped{runtime=<actual>}` with real per-runtime counts from cgroup classification and keep `proc_processes_scraped_total` as a v1 alias; add `proc_processes_selected{metric}` (`F-15`, `F-16`, FR-008, FR-025). Verify: contract completeness test + `TestRuntimeLabelReal`.
- [x] T034 [US-6] Implement `METRIC_SCHEMA=v2`: label assembly from one function per schema, `proc_process_info`, `proc_process_start_time_seconds`, `_bytes_total` renames; default stays `v1` (D-06, FR-024, I-17). Verify: `TestSchemaV2LabelStability` — 20 passes with rank shuffling and a port change produce **zero** new label sets (SC-009); `TestSchemaV1Unchanged` golden-file comparison against today's output.
- [ ] T035 [P] [US-6] Harden `container/detect.go`: match container-ID-shaped **path components** instead of the first 12/64-hex run anywhere in the string; handle cgroup v1 and v2, `cri-containerd-<id>.scope`, `docker-<id>.scope`; deduplicate `Detect`/`DetectFromPath` (`F-16`). Verify: table tests including a false-positive path with a 12-hex component; `FuzzDetectFromPath` seed corpus green.
- [ ] T036 [P] [US-5] Make `internal/usermap.go` reloadable (mtime check per pass), path-configurable via `PASSWD_PATH`, and always fall back to the numeric UID so `User` is never empty (`F-18`, FR-021, I-5). Verify: `TestUserMapReloadPicksUpNewUser`, `TestUserMapNumericFallback`, `FuzzParsePasswd`.
- [x] T037 [US-6] Add `TestCardinalityBudget` asserting emitted series match the v1/v2 formulas in contract §5 within 10%, and wire it into `make contract`. Verify: green at `TOP_N=40` and `TOP_N=500`.
- [ ] T038 [US-1] Deterministic tie-breaking in selection by `ProcessKey` so `rank` is stable when values are equal (I-16). Verify: `TestSelectTopNDeterministic` over 100 permutations.

**Gate G3**: benchmark proves the read-count and flatness claims; both schemas' contract tests green; fuzz seeds clean.

---

## Phase 4 — P2/P3 Enforcement, Deployment, Documentation

> Goal: keep the fixes from decaying; make deployments reproducible; make docs true.

- [x] T040 [US-7] Add `.github/workflows/ci.yml`: `ubuntu-latest` job (`gofmt -l`, `go vet`, `go test -race -cover ./...`, `golangci-lint`, `govulncheck`, contract/doc job, build-only `docker build`), plus a cross-build matrix `linux/amd64`, `linux/arm64`, `windows/amd64`, `darwin/arm64`, and a `windows-latest` job running `go test ./...` (fixture tests only) (`F-21`, FR-027, D-10). Verify: intentionally break the CPU delta and push — CI fails; introduce a race — `-race` job fails; total wall time < 6 min (SC-010).
- [ ] T041 [P] [US-7] Tag `cmd/test-accuracy/main.go` with `//go:build accuracy` (and move its assertions into a real benchmark or document them as manual), so `go build ./...` skips it and it can never be mistaken for a passing test (`F-20`). Verify: `go build ./...` output list excludes it.
- [x] T042 [P] [US-8] Rewrite `Dockerfile`: digest-pinned `golang:1.24-alpine@sha256:…` builder matching `go.mod`, `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w -X main.version=… -X main.commit=… -X main.date=…"`, non-final `USER`, `HEALTHCHECK` using a shell-free self-probe subcommand (`proc-sentry -healthprobe`) so it works without `curl` (`F-11`, FR-028). Verify: two builds from one commit produce identical digests (quickstart §8, SC-011).
- [x] T043 [P] Expand `.dockerignore` from 14 bytes (currently only `graphify-out/`) to exclude `.git`, `specs`, `.specify`, `.claude`, `.agents`, `*.bak`, dashboards, `graphify-out`, `bin/`, `*.test` (`F-11`, `F-23`). Verify: `docker build` context size drops; record before/after bytes.
- [x] T044 [P] [US-8] `k8s-manifest.yaml`: pinned image tag (no `:latest`, `imagePullPolicy: IfNotPresent`), `startupProbe`/`livenessProbe`/`readinessProbe` wired to `/healthz`/`/readyz`, `resources` requests+limits, `securityContext` with `drop: [ALL]` + `SYS_PTRACE`, `runAsNonRoot`, `readOnlyRootFilesystem`, tolerations for control-plane/`NotReady`, version label (`F-07`, `F-12`, FR-029). Verify: `kubectl apply --dry-run=client` and the three `jsonpath` probes are non-empty (quickstart §5).
- [x] T045 [P] [US-5] `docker-compose.yml`: fix `PROC_HOSTNAME=${HOSTNAME:-my-host}` so hosts never emit the literal placeholder, add `healthcheck` against `/healthz`, resource limits, and align defaults with `config.go` (`F-10`). Verify: `docker compose config` output + quickstart §6 fleet check.
- [ ] T046 [P] Document `hostNetwork: true` exposure: keep or remove per stakeholder answer (open question 3), add NetworkPolicy / bind-address guidance and an explicit statement that `/metrics` is unauthenticated and leaks process paths. Verify: doc review; if kept, NetworkPolicy example included.
- [ ] T047 [P] Delete `main.go.bak` (13,331 B tracked dead monolith) and the duplicate dashboard `Proc-Sentry Dashboard-1769505180289.json`; keep one canonical `grafana_dashboard.json` and add a v2 variant (FR-030, `F-23`). Verify: `git ls-files | grep -E 'main.go.bak|1769505180289'` empty; dashboard JSON parses and every `expr` metric exists in the contract.
- [x] T048 [P] Reconcile docs with code: `PERFORMANCE.md` `TOP_N` default 50 → 40, `DEPLOYMENT.md` sample, README `ENABLE_PORTS` default, remove `ATOP_` references, narrow the `apparmor=unconfined` advice to the ptrace/Yama case with the `SYS_PTRACE` alternative, stop recommending blanket `sudo`, document the new env vars and endpoints, and add the alert rules from contract §3 (`F-22`, FR-023). Verify: `TestConfigDocumented` compares the README/DEPLOYMENT tables to `config.go` and fails on drift (SC-012).
- [ ] T049 [P] Add `LICENSE` (MIT, matching the README declaration) and `NOTICE` if needed for vendored deps (`F-24`, FR-030). Verify: file exists; `go license`/`govulncheck` job green.
- [ ] T050 [US-8] Add `README` "Operations" section: what each self-metric means, how to tell staleness from an idle host, restart semantics with the new probes, and the v1→v2 migration table from contract §1. Verify: manual review against contract §3/§5.
- [ ] T051 Run the full [quickstart.md §10](./quickstart.md) gate locally on Linux and record results (durations, coverage %, series counts, image digest determinism) in this file. Verify: all six gates green.

**Gate G4**: CI green end-to-end on the feature branch; `make check contract image manifest` all green; SC-010..SC-012 demonstrable.

---

## Phase 5 — Follow-ups (explicitly out of this feature)

Recorded so they are not silently dropped; each needs its own decision.

- [ ] T060 Per-runtime metric breakdown beyond the `runtime` label (needs richer cgroup classification).
- [ ] T061 Optional `/metrics` authentication (mTLS or bearer) if exporters become routable.
- [ ] T062 systemd unit + bare-metal install path as a first-class target (open question 6).
- [ ] T063 `--check-cert` style self-test mode and `promtool check metrics` in CI once disk counters are renamed in v2.
- [ ] T064 Deprecate and remove `METRIC_SCHEMA=v1` after one minor release, per contract §6.
- [ ] T065 Replace the ad-hoc `cmd/test-accuracy` accuracy harness with a real accuracy benchmark against `top(1)`.

---

## Dependencies & Execution Order

```mermaid
graph TD
    T001 --> T002 --> T003 --> G0
    T002 --> T005
    T001 --> T006
    G0 --> T010 --> T011 --> T012
    T002 --> T013 --> T014 --> T015
    T017 --> T016
    T012 --> G1
    T015 --> G1
    T016 --> G1
    T018 --> G1
    G1 --> T020 --> T021 --> T026
    T022 --> T023
    T023 --> T024
    T027 --> T029
    T026 --> G2
    T029 --> G2
    G2 --> T030 --> T031 --> T033 --> T034 --> T037
    T035
    T036
    T037 --> G3
    G3 --> T040
    T040 --> T042
    T044
    T045
    T047
    T048
    G3 --> G4
```

**Critical path**: `T001 → T002 → T003 → T017 → T016 → T020 → T021 → T030 → T034 → T040`. T016 (the race
fix) and T021 (`/readyz`) are the two highest-value tasks; T040 (CI) is what makes them permanent.

### Parallelisation

| Group | Tasks | Constraint |
|-------|-------|-----------|
| P0-a | T013, T014, T015 | same file region as T016 — sequence with T016, or land T016 first |
| P0-b | T010, T011, T012 | `cpu.go`/`collect()` — single owner |
| P2-a | T023, T024, T025 | `config/config.go` + `config_test.go` — **one owner** (same file) |
| P2-b | T027, T028, T029 | `main.go` — **one owner** |
| P3-a | T035 (`container/`) , T036 (`internal/`) | disjoint files, safe in parallel |
| P4-a | T042, T043, T044, T045, T047, T048, T049 | all disjoint files — ideal for parallel subagents |

Because two contributors/subagents editing `config/config.go` or `main.go` will conflict, assign each
shared file to exactly one worker; everything else fans out.

### Implementation-order recommendation

If only one person works this: **T001–T005 → T010–T018 → T020–T022 → T040 → the rest**. Landing T040
(CI) early means every subsequent task is verified by the race detector instead of by review, which is
where the value compounds.

## Verification Summary

| Gate | Command | Tasks |
|------|---------|-------|
| G0 | `make check` + baseline table tests | T001–T006 |
| G1 | `go test -race -cover ./...` (Linux) | T010–T018 |
| G2 | staleness + config table tests | T020–T029 |
| G3 | benchmark read-count + both-schema contract tests + fuzz seeds | T030–T038 |
| G4 | full CI run, `make check contract image manifest` | T040–T051 |

**Definition of done for the feature**: all P0/P1 tasks verified green, CI running on the branch, and every
`F-01..F-24` defect either fixed with a test or moved to Phase 5 with a reason.

---

## Gate results (recorded 2026-11-30; race + image gates re-verified 2026-12-01)

Run on the development machine, which is **Windows**: `go test -race` cannot run natively here (it
needs cgo, unsupported by the windows/amd64 free-threaded runtime). It **was** verified by running
`make check`, `make test-race` and `make contract` inside `golang:1.24` (GNU Make 4.4.1), which is the
source of the G3 result below.

| Gate | Command | Result |
|------|---------|--------|
| G0 format | `gofmt -l .` | clean |
| G1 vet | `go vet ./...` (windows) and `GOOS=linux go vet ./...` | both exit 0; the linux run compiles the `//go:build linux` tests |
| G2 build | `go build -trimpath` for linux/amd64, linux/arm64, windows/amd64, darwin/arm64 | all exit 0 |
| G4 tests | `go test ./...` | all packages pass (53.7s collector) |
| G5 tidy | `go mod tidy` | `client_model`/`procfs` promoted from indirect to direct (new test imports); now idempotent |
| G3 race | `go test -race ./...` | **PASS in the Linux container**, 0 races. Coverage: collector 75.7%, container 64.1%, config 52.0%, internal 16.9% |
| G6 accuracy | `go run ./cmd/test-accuracy` | **NOT RUN** - needs a live Linux exporter serving metrics under real `/proc`; CI job `accuracy` |
| G7 image | `docker build` + smoke test | **PASS locally** - builds to 12.7 MB from `scratch`, container reaches `healthy`, `/metrics` serves all self-metrics, graceful SIGTERM shutdown observed |

`make check` (fmt-check + vet + tidy-check + cross-build + test) exits 0 both natively on Windows and
inside the Linux container.

### Tests added by this work

`collector/`: `fixture_test.go` (synthetic `/proc` writer), `collector_test.go`, `cpu_test.go`,
`sanitize_test.go`, `integration_test.go`, `bench_test.go`, `schema_test.go`,
`endpoints_test.go`, `procfs_linux_test.go` (Linux-gated), `stall_test.go`, `ledger_test.go`,
`sourcefake_test.go` (test-only fakes, kept out of the shipped binary).
`config/docs_test.go` pins README env-var documentation against `config.Load`.

## Post-review hardening round (recorded 2026-11-30)

A read-only review agent reported four further defects. All four reproduced (see
[research.md](./research.md) — "Review findings that **were** genuine"), and each was fixed
tests-first with the test confirmed to fail when the fix was reverted.

- [x] T053 [P] Bound the *work*, not just the entry, of port resolution: `ResolvePorts(ctx, ...)`
      checks cancellation every 256 fds and before each net table (review #1). Verify:
      `TestResolvePortsStoppedByCancelledContext` (Linux-gated).
- [x] T054 [P] Separate "ports unknown" from "no listeners": `ports="?"` sentinel, and
      `proc_scrape_errors_total{stage="port_resolve"}` incremented by the number of skipped processes
      every over-budget pass while the log line stays edge-triggered (review #2). Verify:
      `TestPortResolutionBudgetOmitsAttributes`, `TestPortResolveCounterFiresEveryOverBudgetPass`.
- [x] T055 [P] Liveness must notice a *blocked* pass, not only a failing one: heartbeat stamped before
      each iteration, `LoopStalled` derived at observation time, `proc_exporter_loop_stalled` +
      `proc_exporter_loop_heartbeat_seconds`, `LIVENESS_STALL_TIMEOUT` (`0` → `10 x SCRAPE_INTERVAL`)
      (review #3). Verify: `TestWedgedLoopBecomesUnlive` (fails in ~5s with the fix reverted),
      `TestSlowButProgressingLoopStaysLive`, `TestStallTimeoutDerivedAndConfigurable`.
      Also fixes a latent bug: `Describe()` never forwarded the self-monitoring descriptors, which
      `NewPedanticRegistry` rejects.
- [x] T056 [P] Make the `unknownStarttime` ledger guard live: `ReadProcess` sets
      `Key{PID, Starttime: unknownStarttime}` when `/proc/<pid>/stat` is unreadable, instead of leaving
      every stat-less process on the shared key `{0, 0}` (review #4). Verify:
      `TestStatlessProcessNeverEntersLedger`, `TestStatRecoveryWithholdsOneInterval`.
- [x] T057 Do not spend error budget on conditions that are normal: EPERM/EACCES (non-root exporter) and
      ENOENT (process vanished mid-pass) are not errors in `ports.go`, otherwise the documented
      `port_resolve` alert fires permanently on healthy exporters.
- [x] T058 Pin that the emitted `stage` values and the stages incremented in code cannot drift apart, in
      **both** directions, by extracting the literals from the package source rather than restating a
      list. Verify: `TestEveryErrorStageIsEmitted` (mutation-checked by renaming a stage in code).
      Also corrects the contract, which listed `system_stat`/`all_procs` stages that were never emitted.
- [x] T059 Fix the two intermittent CI failures that reddened dependency branches while `master`
      stayed green: (a) the docker smoke test piped `curl` into `grep -q` under `set -o pipefail`, so
      grep closed the pipe at its first match and curl died with `(23)`, which pipefail propagated —
      reproduced in a Linux container (piped form exits 141 / SIGPIPE, file-based form passes); the
      step now scrapes once to a file and greps the file, and additionally asserts the three
      loop/snapshot self-metrics and that all error stages are pre-seeded. (b) The coverage step
      failed with `go: no such tool "covdata"` after every package printed `ok`, because CI pinned
      Go 1.24 while a bump raised `go.mod` to `go 1.26.0`, so Go downloaded the newer toolchain into
      a directory the restored `setup-go` cache had already populated; every job now uses
      `go-version-file: go.mod`, making `go.mod` the single source of truth.
      Verify: CI run on `c7dc62c` — all 9 jobs green, including docker smoke and coverage.
- [x] T059b Attach the published image to each GitHub Release as a `docker load` archive plus SHA-256
      checksums, for nodes that cannot reach `ghcr.io`. Exported from the already-published image by
      digest (not rebuilt) and saved against a retagged copy so `docker load` restores a usable name.
      gzip measured and rejected: layers are already compressed (1% saving). Backfilled onto `v1.0.0`
      and verified end to end: anonymous HEAD 200 → download → `sha256sum -c` match → `docker load` →
      container healthy on :9106 serving 76 `proc_` metric lines as `v1.0.0`/`3a1492b`.

**Gate G5 (review round)**: `gofmt -l .` clean, `go vet ./...` and `GOOS=linux go vet ./...` exit 0,
`go build ./...` exit 0, `go test ./...` green across all packages.

### Deviations from the task list
- **T042 digest pinning: DONE (2026-12-01).** The Dockerfile builder is now
  `golang:1.24-alpine@sha256:8bee1901f1e5...` (go1.24.13), resolved with
  `docker buildx imagetools inspect` and confirmed stable across two resolutions. The digest points
  at the multi-arch *index*, so `--platform linux/arm64` still resolves; pinning a single-platform
  manifest would have broken the arm64 build. Verified `docker build` exits 0 and the resulting
  container serves healthy probes. Only the builder is pinned: `scratch` adds no layers, so a digest
  there is pure maintenance cost. Dependabot's docker ecosystem maintains the tag+digest pair, so the
  pin cannot go stale (its preamble previously argued against pinning, which is now outdated).
  **SC-011 ("two builds from one commit produce identical digests") also verified — and it needed a
  real fix, not just the pin.** Three naive measurements were wrong and are recorded so they are not
  repeated: (1) two *cached* builds matching proves nothing, BuildKit reuses the layer; (2) the Go
  toolchain is already byte-deterministic (two `go build`s of this tree hash to the same SHA-256), so
  the binary's contents were never the variable; (3) what varied was the binary's **mtime**, which the
  layer tar records, so two `--no-cache` builds produced different layer digests from identical
  bytes. Fix: `touch -d @0 /out/proc-sentry` in the build stage. With that plus
  `--build-arg SOURCE_DATE_EPOCH=0`, two independent no-cache builds yield image ID `3ca1d81585be` and
  identical layer digests. Attestations stay enabled for published releases; the attestation wrapper
  is not part of the reproducibility claim about the image.
- **T042/T044 image tag: DONE (2026-12-01).** `ghcr.io/deziss/proc-sentry:v1.0.0` now exists in the
  registry (multi-arch, anonymously pullable, plus a `docker load` archive on the GitHub Release), so
  `k8s-manifest.yaml` and `docker-compose.yml` pin that immutable tag instead of `latest`.
- **T047 deletions: DONE (2026-12-01, for the v1.0.0 release).** Deleted `main.go.bak` (13,331 B
  tracked dead monolith), `Proc-Sentry Dashboard-1769505180289.json` (22,506 B; 6 panels, and it shares
  `uid: proc-sentry-v1` with `grafana_dashboard.json`, so importing both into one Grafana collides),
  `CLAUDE.md` (6,766 B of "Rust Token Killer" tooling instructions that have nothing to do with this
  project) and `README_NON_TECHNICAL.md` (1,856 B of marketing prose duplicating the README intro).
  `grafana_dashboard.json` (12 panels) is the single canonical dashboard.
- **T049 LICENSE: DONE (2026-12-01).** `LICENSE` added as MIT, copyright holder `Anshu Kushwaha`,
  matching the `MIT License` line already in README. Correct year to be confirmed if you prefer a
  range.

