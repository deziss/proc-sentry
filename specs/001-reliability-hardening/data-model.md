# Data Model: Reliability & Robustness Hardening

**Feature**: `001-reliability-hardening` | **Date**: 2026-11-30 | **Plan**: [plan.md](./plan.md)

This document defines the entities the exporter owns, their invariants, and their state transitions.
Ownership and mutation rules are the point: the Critical defects `F-01`/`F-04` are both violations of the
rules below, so each entity states explicitly **who may write it** and **when**.

## Ownership Model (normative)

```mermaid
graph LR
    P[/"Linux /proc"/] -->|only reader| CL[Collection Loop<br/>single writer]
    CL -->|builds| PS[Process Sample]
    CL -->|writes| TL[Tick Ledger]
    PS -->|immutable| SN[Snapshot]
    TL -->|deltas| PS
    SN ==>|atomic publish, copy-on-write| AT[("atomic.Pointer<br/>Snapshot")]
    AT -->|read-only load| CO["Collect()<br/>scrape path"]
    CO -->|writes nothing| EM[prometheus.Metric]
```

**Rule 1** — the collection loop is the *only* writer of `Process` fields and of the Tick Ledger.
**Rule 2** — a published `Snapshot` is never mutated; a new snapshot replaces it atomically.
**Rule 3** — `Collect()` may allocate local copies; it must not write to anything reachable from the
published snapshot. Violating Rule 3 is defect `F-01`.
**Rule 4** — every `/proc` read happens in the collection loop, never in `Collect()`. Violating Rule 4 is
defect `F-13`.

---

## Entity: `ProcessKey` — process identity

Replaces the bare `int` PID used today for the Tick Ledger (`F-04`).

| Field | Type | Source | Notes |
|-------|------|--------|-------|
| `PID` | `uint64` | `procfs.Proc.Pid` | may be recycled by the kernel |
| `Starttime` | `uint64` | `procfs.ProcStat.Starttime` (field 22, clock ticks since boot) | makes identity unique across PID reuse |

**Invariants**

- I-1: two distinct processes observed in the same collection pass never share a `ProcessKey`.
- I-2: a `ProcessKey` never repeats across passes with different cumulative-tick histories (holds with
  probability ~1; PID reuse with an identical start tick is not a realistic case).
- I-3: `Starttime` is read from the *same* `stat` read that produced the ticks, so the pair cannot be
  torn between two different processes.

**Why not wall-clock `CreateTime()`**: it needs boot time per pass and involves float rounding; the raw
tick value is exact and already available (D-03).

---

## Entity: `Process` — one process, one instant

The existing struct, with ownership tightened and two fields reclassified.

| Field | Type | Category | Written by | Notes |
|-------|------|----------|-----------|-------|
| `Key` | `ProcessKey` | identity | collection loop | **NEW**; replaces PID-only lookups |
| `PID` | `int` | identity | collection loop | kept for the `pid` label |
| `User` | `string` | attribute | collection loop | from `status` UID + user map; MUST always be non-empty (numeric UID fallback, `F-18`) |
| `Command` | `string` | attribute | collection loop | from `comm`; sanitised, ≤ 255 B |
| `Runtime` | `string` | attribute | collection loop | `host` or runtime name from cgroup classification |
| `ContainerID` | `string` | **expensive attribute** | collection loop, emit candidates only | from `cgroup`; `F-13`, `F-16` regex fix |
| `Ports` | `string` | **expensive attribute** | collection loop only, emit candidates only | **must never be written from `Collect()`** (`F-01`) |
| `FullPath` | `string` | **expensive attribute** | collection loop, emit candidates only | from `exe` readlink; sanitised, length-capped |
| `Ticks` | `float64` | measurement | collection loop | `CPUTime()`, already **seconds** (`userHZ`=100) |
| `CPUPct` | `float64` | derived | collection loop | NaN/Inf filtered before export (`F-06`) |
| `MemRSS` | `float64` | measurement | collection loop | `rss × pageSize` bytes |
| `DiskRead` / `DiskWrite` | `float64` | measurement | collection loop | cumulative bytes since process start → **counter semantics** (`F-15`) |
| `ProcfsProc` | `*procfs.Proc` | internal handle | collection loop | only valid during the pass that created it; never dereferenced from the scrape path |

**Invariants**

- I-4: once a `Process` is referenced by a published `Snapshot`, none of its fields change. Ever.
- I-5: `User` is never empty.
- I-6: every `string` field destined for a label is valid UTF-8, contains no ASCII control characters,
  and is within its documented length cap (`F-03`).
- I-7: `CPUPct` is finite, or the value is not exported at all.
- I-8: a partial read leaves the process present with documented zero/absent semantics rather than being
  dropped (`F-17`). At least one of `stat`/`status` must succeed for the process to exist at all.

**Reclassification of `Ports`, `FullPath`, `ContainerID`**: they are needed only for the ≤ `4 × TOP_N`
processes that are actually emitted, so the loop resolves them for emit candidates instead of for every
process (or, worse, for every scrape).

---

## Entity: `TickLedger` — previous-interval CPU accumulator

`map[ProcessKey]tickSample`, wholly owned by the collection loop.

| Field | Type | Notes |
|-------|------|-------|
| key | `ProcessKey` | **not** PID (`F-04`) |
| `Ticks` | `float64` | cumulative CPU seconds at that observation |
| `SeenAt` | `time.Time` | for age-based eviction |

**Lifecycle per pass**

1. Build `newLedger` from the current pass's samples.
2. For each sample, look up the previous entry by `ProcessKey`.
   - found → compute delta (`computeCPUPercent`)
   - absent → **first observation**: emit no CPU value (FR-007)
3. Replace the ledger with `newLedger` under the loop's own lock.

**Invariants**

- I-9: the ledger is bounded by the live process set; entries for processes absent for `N ≥ 2`
  consecutive passes are dropped. (Today it is already replaced per pass — the "unbounded leak" claim was
  disproved; the *correctness* defect is the key, not the growth.)
- I-10: the ledger is never readable from the scrape path.

---

## Entity: `SystemTimeSample` — the CPU denominator

| Field | Type | Notes |
|-------|------|-------|
| `Total` | `float64` | `User+Nice+System+Idle+IOWait+IRQ+SoftIRQ+Steal` — **excludes** `Guest`/`GuestNice` (`F-05`) |
| `NumCPU` | `int` | `len(stat.CPU)`; ≥ 1 |

**Invariants**

- I-11: numerator and denominator use the same accounting definition.
- I-12: if `ΔTotal ≤ 0`, the pass records `DeltaUnavailable` and no CPU values are computed; no
  fabricated denominator (`F-06`, D-05).

---

## Entity: `Snapshot` — the immutable published view

The only thing `Collect()` reads.

| Field | Type | Notes |
|-------|------|-------|
| `Samples` | `[]*Process` | full live process set |
| `Sequence` | `uint64` | monotonic; identifies the pass that produced it |
| `CollectedAt` | `time.Time` | wall clock at publication |
| `Scanned` | `int` | processes found by `AllProcs()` |
| `Collected` | `int` | processes that survived reading |
| `ByRuntime` | `map[string]int` | real per-runtime counts (`F-16`) |
| `DeltaState` | `enum` | `OK` \| `FirstPass` \| `DeltaUnavailable` |
| `Lists` | `[dimCount][]*Process` | ranked top list per dimension, order given by `DimNames` |
| `Union` | `[]*Process` | every process selected by at least one dimension, sorted by PID |
| `Counts` | `[dimCount]int` | processes that passed the non-zero filter per dimension |

There is deliberately **no** `Duration` field: pass duration is observed directly into the
`proc_scrape_duration_seconds` histogram on the loop, and storing it in the snapshot would create a
second, racing copy of the same value. Rank is likewise not a snapshot field — it lives in
`Process.ranks` (`[dimCount]int`, 1-based, `0` meaning "not ranked in that dimension") and is written
by `rankDimensions` before publication.

**Publication**: `atomic.Pointer[Snapshot]` store. Readers use `Load()`; no lock is taken on the scrape
path. The existing `sync.RWMutex` remains for the loop's private state (ledger, previous system time).

**Invariants**

- I-13: `Sequence` strictly increases.
- I-14: `SnapshotAge = now − CollectedAt` is exported as a metric and drives readiness (FR-010).
- I-15: a pass that fails does **not** publish; the previous snapshot stays live, and the consecutive
  failure counter increases (FR-009). `SnapshotAge` therefore grows exactly when the loop is unhealthy,
  which is the signal that makes today's silent staleness (`F-08`) alertable.

---

## Entity: `Selection` — Top-N union

Produced by the existing, already-tested `SelectTopN`.

| Property | Value |
|----------|-------|
| Members | union of top `TOP_N` by CPU, MEM, disk-read, disk-write |
| Maximum size | `4 × TOP_N` (default 160; at `TOP_N=500` → 2000) |
| Determinism | ties broken by `ProcessKey` so ranking is stable across passes |

**Invariants**

- I-16: selection does not reorder or mutate the snapshot's slice (`Collect()` must copy before sorting —
  it does this today, and must keep doing it).
- I-17: under `METRIC_SCHEMA=v2`, `rank` is **not** a label, so a rank change must not change any
  label-set (SC-009).

---

## Entity: `Configuration` — validated startup inputs

One canonical spelling per knob. Legacy `ATOP_*` aliases are removed (`F-22`).

| Variable | Type | Default | Valid | Validation error |
|----------|------|---------|-------|------------------|
| `METRICS_PORT` | string | `9105` | `1–65535` | "METRICS_PORT must be a TCP port 1-65535, got %q" |
| `TOP_N` | int | `40` | `1–500` | unchanged (already correct) |
| `SCRAPE_INTERVAL` | duration | `5s` | `1s–5m` | unchanged (already correct) |
| `ENABLE_DISK_IO` | bool | `true` | `strconv.ParseBool` | "ENABLE_DISK_IO must be a boolean (true/false/1/0/yes/no), got %q" (`F-09`) |
| `ENABLE_PORTS` | bool | `true` | `strconv.ParseBool` | same form |
| `PROCFS_PATH` | path | `/proc` | exists, readable, contains `stat` | "PROCFS_PATH %q is not a usable procfs mount: %v" (`F-13` startup check) |
| `PROC_HOSTNAME` | string | `os.Hostname()` | non-empty | no placeholder default (`F-10`) |
| `PASSWD_PATH` | path | `/etc/passwd` | optional | missing file ⇒ numeric UID fallback (`F-18`) |
| `METRIC_SCHEMA` | enum | `v1` | `v1`, `v2` | unknown value rejected at startup |
| `PORT_RESOLVE_BUDGET` | duration | `500ms` | `10ms–5s` | bounds expensive port resolution (FR-016) |

**Invariants**

- I-18: `Load()` either returns a fully valid `Config` or a non-nil error; there is no partially-valid
  configuration and no silently-ignored value.
- I-19: every variable here appears in the README/DEPLOYMENT tables, enforced by a test (`F-22`).
- I-20: `Config` is immutable after construction (no field is written after `Load()` returns).

---

## Entity: `ExporterHealth` — self-state behind the endpoints

| Field | Type | Consumed by |
|-------|------|-------------|
| `LastSuccess` | `time.Time` | `/readyz`, `proc_exporter_last_scrape_success` |
| `ConsecutiveFailures` | `int` | `/healthz` → liveness |
| `SnapshotAge` | `time.Duration` | `/readyz`, `proc_exporter_snapshot_age_seconds` |
| `Panics` | counter | `proc_scrape_panics_total` |
| `Errors` | counter | `proc_scrape_errors_total` |
| `Version`/`Commit`/`BuildDate` | string | `proc_exporter_build_info` (FR-011) |

**Readiness rule** (FR-009): ready ⇔ `SnapshotAge ≤ 3 × SCRAPE_INTERVAL` **and**
`ConsecutiveFailures < 3` **and** at least one successful pass has completed.

**Liveness rule** (FR-009): live ⇔ the HTTP handler is reachable **and**
`ConsecutiveFailures < max(3, ceil(LIVENESS_FAILURE_THRESHOLD))`. A wedged (not merely failing) loop is
caught because a watchdog deadline on the loop's last progress feeds the same counter.

**State machine**

```mermaid
stateDiagram-v2
    [*] --> Starting: process start
    Starting --> Ready: first pass OK (startup probe window)
    Starting --> Failed: PROCFS_PATH unusable -> exit non-zero
    Ready --> Stale: snapshot age > 3x interval
    Ready --> Degraded: consecutive failures >= 3
    Stale --> Ready: fresh snapshot published
    Degraded --> Ready: pass succeeds, counter resets
    Degraded --> [*]: liveness probe fails -> container restart
    Stale --> [*]: never recovers -> readiness removed from Service
```

---

## Field-mapping: current → target

| Current | Target | Reason |
|---------|--------|--------|
| `procTicks map[int]float64` | `ledger map[ProcessKey]tickSample` | `F-04` PID reuse |
| `snapshot []*Process` + `sync.RWMutex` | `atomic.Pointer[Snapshot]` | Rules 1-3; adds `Sequence`/`CollectedAt` (`F-08`) |
| `p.Ports` written in `Collect()` | written in the loop, emit candidates only | `F-01`, `F-13` |
| `lastSysTime` from `CPUTotal` (guest-inclusive) | guest-exclusive sum | `F-05` |
| `if sysDiff <= 0 { sysDiff = 1 }` | `DeltaState = DeltaUnavailable`, withhold | `F-06` |
| `userMap map[string]string` built once | reloadable `*UserMap` with mtime check | `F-18` |
| `ScrapeDuration *prometheus.Histogram` | `prometheus.Histogram` | pointer-to-interface is unintended |
| self-metrics registered separately in `main.go` | emitted through the collector's `Describe`/`Collect` | weakens registry consistency checking |
| `ReadProcess` all-or-nothing | partial-tolerant, error-classified | `F-17` |

## Test fixtures (`collector/testdata/proc`)

Derived from verified probe results; the fixture writer must honour both gotchas.

| File | Requirement | Verified fact |
|------|-------------|---------------|
| `<pid>/stat` | **52 fields**; `utime`=f14, `stime`=f15, `starttime`=f22, `vsize`=f23, `rss`=f24 | a short line makes `Proc.Stat()` return `EOF` and the process is silently skipped |
| `<pid>/status` | `Uid:`/`Gid:` with **lowercase `id`** | `UID:` silently parses as zeros |
| `<pid>/io` | `read_bytes:`/`write_bytes:` | absent file is an error, which production tolerates |
| `<pid>/comm` | may contain deliberately invalid UTF-8 | exercises `F-03` sanitisation |
| `<pid>/cgroup` | v1 and v2 layouts, `cri-containerd-<64hex>.scope`, and a false-positive path with a 12-hex component | `F-16` container detection |
| `<pid>/net/tcp` | little-endian hex port + state `0A` (listen) + inode | `NewFS(root/<pid>).NetTCP()` verified returning `port=8081, inode=98765` |
| `stat` (root) | `cpu ...` aggregate with non-zero `guest` | `F-05`; also `len(CPU)` for core count |

Only `Executable()` and `FileDescriptorTargets()` need real Linux `/proc`; tests for those are gated with
`runtime.GOOS == "linux"`.
