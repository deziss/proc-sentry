# Metric Contract: Proc-Sentry

**Feature**: `001-reliability-hardening` | **Date**: 2026-11-30

This file is the **single source of truth** for everything the exporter exposes. Decided in
[`research.md`](./research.md) D-09 because three separate documents restated the same facts and had
drifted (`F-22`).

Rules:

1. A metric that is not listed here MUST NOT be emitted. A CI test asserts this.
2. Every panel of the canonical dashboard MUST reference a metric listed here.
3. Name, type and label changes are contract changes: bump `METRIC_SCHEMA`, document the migration, ship a
   dashboard variant, keep the old shape working until v1 is explicitly deprecated.

Exported namespace: `proc_*`. No `namespace`/`subsystem` fields are used — names are written out in full
in `NewDesc`/`Opts`.

---

## 1. Top-N process metrics

### v1 (default — byte-compatible with today's exporter)

All four metrics share the label set
`{pid, user, command, runtime, rank, hostname, container_id, ports, full_path}`.

| Metric | Type | Value | Unit | Help |
|--------|------|-------|------|------|
| `proc_process_top_cpu_percent` | gauge | `CPUPct` | percent, per-core scale (100% = 1 core) | "Top processes by CPU percentage (per core scale, 100% = 1 core)" |
| `proc_process_top_memory_bytes` | gauge | `MemRSS` | bytes (RSS) | "Top processes by RSS Memory in bytes" |
| `proc_process_top_disk_read_bytes` | **counter** (was gauge; `F-15`) | `DiskRead` | bytes since process start | "Top processes by Disk Read bytes" |
| `proc_process_top_disk_write_bytes` | **counter** (was gauge; `F-15`) | `DiskWrite` | bytes since process start | "Top processes by Disk Write bytes" |

**Emission rules (v1 and v2)**

- A metric is emitted for a process only if its value is non-zero (unchanged from today).
- `CPU`: never emitted for a first-observation process (FR-007) or when the interval delta is unavailable
  (FR-006). Consumers must therefore treat a missing CPU series as "unknown", not "idle".
- `NaN`/`±Inf` values are never emitted (they are filtered, not clamped).
- `rank` is 1-based per metric family, so the same process can be `rank="1"` on memory and `rank="7"` on CPU.
- Label values derived from `/proc` are sanitised: valid UTF-8, ASCII control characters stripped,
  `command` ≤ 255 bytes, `full_path` ≤ 4096 bytes, `ports` ≤ 256 bytes, `container_id` ≤ 128 bytes.
- `ports` reserves the value `"?"` to mean "listeners could not be determined this pass" (budget
  exhausted, or `/proc/<pid>/fd` unreadable for a reason other than permission). It is distinct from
  `""`, which means "no listening sockets" (including the normal non-root case where the directory is
  owner-readable and therefore unreadable by the exporter). Because `ports` is part of v1 series
  identity, collapsing unknown into `""` would re-identify a listening process as a non-listening one
  for as long as the budget stayed exhausted and split its series in two; `?` is a stable value that
  can be alerted on and filtered out.

**Sanitisation is not failure**: a sanitised value does not increment `proc_scrape_errors_total`.

### Known v1 deficiencies (accepted, documented, opt-out available)

| Issue | Effect | Workaround |
|-------|--------|-----------|
| `rank` is a label (`F-14`) | a long-lived process creates a new series whenever its rank changes — the dominant source of TSDB churn | use `METRIC_SCHEMA=v2` |
| `ports` is a label (`F-14`) | a process that opens a new listener creates a new series | use `METRIC_SCHEMA=v2` |
| `full_path` is a label (`F-14`) | high-cardinality, high-byte label; also requires `SYS_PTRACE` to populate | use `METRIC_SCHEMA=v2` |
| disk metrics carry no `_total` suffix while now being counters | `promtool check metrics` style warning | renamed in v2 |

### v2 (`METRIC_SCHEMA=v2`)

Top-N series become schema-stable: identity labels only, so a rank/port/path change creates **zero** new
series (SC-009).

| Metric | Type | Labels |
|--------|------|--------|
| `proc_process_top_cpu_percent` | gauge | `{pid, hostname}` |
| `proc_process_top_memory_bytes` | gauge | `{pid, hostname}` |
| `proc_process_top_disk_read_bytes_total` | counter | `{pid, hostname}` |
| `proc_process_top_disk_write_bytes_total` | counter | `{pid, hostname}` |
| `proc_process_info` | gauge (value always `1`, info-style) | `{pid, hostname, user, command, runtime, rank_cpu, rank_mem, rank_disk_read, rank_disk_write, container_id, ports, full_path}` |
| `proc_process_start_time_seconds` | gauge | `{pid, hostname}` — absolute start time; makes PID reuse visible in queries |

`proc_process_info` is emitted once per selected process per scrape and is where dashboards look up
`command`, `user`, `container_id`, `ports`. Its label set is stable for the lifetime of a process except
for `rank_*`, so panels join on `pid`:

```promql
topk(10, proc_process_top_cpu_percent{hostname="$node"})
  * on(pid, hostname) group_left(command) proc_process_info{hostname="$node"}
```

**Migration** — v2 renames and relabels. For each existing panel:

| v1 query | v2 query |
|----------|----------|
| `proc_process_top_cpu_percent{hostname="n1"}` | `proc_process_top_cpu_percent{hostname="n1"} * on(pid,hostname) group_left(command) proc_process_info{hostname="n1"}` |
| `... by (rank)` ordering | `topk(N, ...)` ordering |
| `rate(proc_process_top_disk_read_bytes[5m])` | `rate(proc_process_top_disk_read_bytes_total[5m])` |
| `proc_process_top_memory_bytes{command="nginx"}` | `proc_process_top_memory_bytes{...} * on(pid,hostname) group_left() proc_process_info{command="nginx"}` |

Both dashboards must gain a v2 variant before v1 is deprecated. v1 remains the default for at least one
minor release after v2 ships.

---

## 2. Aggregate process metrics

| v1 name | v2 name | Type | Labels | Notes |
|---------|---------|------|--------|-------|
| `proc_processes_scraped_total` | `proc_processes_scraped` | gauge | `runtime` | `F-16`: v1 keeps the (mis-named) name for compatibility; the `runtime` label reports the **actual** runtime from cgroup classification instead of the hard-coded `"host"`. Summing over `runtime` gives the total, so panels written against v1 keep working. |
| — | `proc_processes_selected` | gauge | `metric` | NEW: how many processes passed the non-zero filter per ranking dimension; distinguishes "no data" from "all idle". |

`runtime` values (closed set, emitted by `container.DetectFromPath` in `container/detect.go`):

| Value | cgroup path marker |
|-------|--------------------|
| `host` | no container marker found (this is the value v1 emitted for every process) |
| `docker` | `docker` |
| `containerd` | `cri-containerd`, `containerd` |
| `podman` | `libpod`, `podman` |
| `kubernetes` | `kubepods`, `crio` |

`crio` and `kubepods` deliberately map to `kubernetes` rather than to their own values. HEAD
mapped `kubepods` to `kubernetes`, so a CRI-O process on a Kubernetes node must keep landing in the
same series it occupied before this work; inventing `crio`/`kubepods` values would be a breaking
label change for every existing `runtime="kubernetes"` panel and alert rule. `unknown` is **not**
emitted: classification always yields `host` as the fallback, which keeps the label set closed.

`proc_processes_selected` `metric` values: `cpu`, `memory`, `disk_read`, `disk_write`
(`DimNames` in `collector/snapshot.go`).

---

## 3. Exporter self-monitoring metrics

These are what make the failure modes in `F-02`, `F-07`, `F-08` alertable. Registered **through the
collector's `Describe`/`Collect`** so registry consistency checking covers them (previously some were
registered separately from `main.go`).

| Metric | Type | Labels | Purpose |
|--------|------|--------|---------|
| `proc_scrape_duration_seconds` | histogram | — | collection-pass duration (unchanged; currently observed on the loop, which is correct — it measures collection cost) |
| `proc_scrape_errors_total` | counter | `stage` | NEW `stage` label: `collect` \| `process_read` \| `metric_build` \| `port_resolve`. Answers "are we failing, and where?" `collect` counts whole-pass failures, which include `/proc/stat` and process-list read failures (the whole pass aborts, so they are not attributed separately). Every stage is pre-seeded to `0` at startup, and a test pins that the set in code and the set emitted cannot drift apart |
| `proc_scrape_panics_total` | counter | `where` | recovered panics, with the site (`collect` \| `loop`). The last line of defence for `F-02` |
| `proc_exporter_snapshot_age_seconds` | gauge | — | `now − Snapshot.CollectedAt`. The single most important new metric: distinguishes an idle host from a dead loop (`F-08`) |
| `proc_exporter_last_scrape_success` | gauge | — | `1` if the last pass succeeded, else `0`. One-metric alert per node |
| `proc_exporter_consecutive_failures` | gauge | — | feeds liveness |
| `proc_exporter_loop_stalled` | gauge | — | `1` when no pass has *started* within `LIVENESS_STALL_TIMEOUT`. Derived at observation time, because a blocked pass cannot increment anything itself. Feeds liveness independently of `proc_exporter_consecutive_failures` |
| `proc_exporter_loop_heartbeat_seconds` | gauge | — | `unix()` value of the most recent pass start, for trending how close the loop is to stalling |
| `proc_exporter_cpu_delta_state` | gauge | `state` | `ok` \| `first_pass` \| `unavailable` — makes withheld CPU visible (`F-06`) |
| `proc_exporter_build_info` | gauge (value `1`) | `version`, `commit`, `date`, `goversion` | answers "which build is on node X" from `/metrics` alone (`F-11`) |

**Required alerts** (documented in DEPLOYMENT.md, one rule per node):

```promql
# Exporter stopped collecting
proc_exporter_last_scrape_success == 0
time() - proc_exporter_last_scrape_success > 0    # see note below

# Snapshot going stale (loop wedged or slow)
proc_exporter_snapshot_age_seconds > 3 * <scrape_interval_seconds>

# The exporter hit a bug it could not survive
increase(proc_scrape_panics_total[15m]) > 0

# The exporter is failing to read /proc
increase(proc_scrape_errors_total[15m]) > 0
```

`proc_exporter_last_scrape_success` is a `0/1` gauge, not a timestamp; staleness is judged with
`proc_exporter_snapshot_age_seconds` (a timestamp metric is deliberately avoided so that `avg_over_time`
cannot silently average a wall-clock value into nonsense).

---

## 4. HTTP endpoints (non-metric contract)

| Path | Method | Meaning | Status codes |
|------|--------|---------|--------------|
| `/metrics` | GET | Prometheus exposition | 200; 500 only on handler-level failure |
| `/healthz` | GET | process + HTTP server responsive; collection loop not repeatedly failing | 200 live, 503 liveness threshold exceeded |
| `/readyz` | GET | a fresh snapshot exists and the loop is healthy | 200 ready, 503 no snapshot / stale / failing |
| `/` | GET | landing page linking to `/metrics` | 200 |

`/health` (no `z`) is kept as an alias of `/healthz` for one release so existing probe configs and the
Compose healthcheck do not break.

**`/readyz` and `/healthz` response body**: JSON `{"status":"ok"|"not_ready","snapshot_age_seconds":N,
"consecutive_failures":N,"sequence":N}`, so `kubectl describe pod` and `curl` are both diagnosable.

---

## 5. Cardinality budget

Let `T = TOP_N`, `S = min(live_processes, 4T)` selected processes, `H` = 1 hostname per node.

**v1 series per node**

```
top-N families : 4 × min(live, T)        (each family emits at most T)
scraped_total  : #runtimes (≤ 7)
self-monitoring: 1 histogram (~13 series incl. _sum/_count) + ~12 single series
─────────────────────────────────────────
default T=40   : ≈ 4×40 + 7 + 25 ≈ 192 series per scrape
worst case T=500: ≈ 4×500 + 7 + 25 ≈ 2032 series per scrape
```

Because `rank`, `ports` and `full_path` are labels in v1, **distinct series over time** grow with rank
permutations, not just with the process count. Empirically each rank change adds a series that survives
`retention` — this is the churn `F-14` describes, and it is why v2 exists.

**v2 series per node**

```
top-N families : 4 × min(live, T)
process_info   : min(live, 4T)          (stable labels ⇒ no churn)
start_time     : min(live, 4T)
─────────────────────────────────────────
default T=40   : ≈ 4×40 + 160 + 160 ≈ 480 series per scrape, and 0 new series from rank/port changes
```

v2 emits more series *per scrape* and infinitely fewer *over time*. The swap is stated explicitly so the
platform team can budget for it. CI measures both and fails if either exceeds the formula by >10%.

---

## 6. Removed / renamed

| Old | New | Breaking? | Migration |
|-----|-----|-----------|-----------|
| `proc_processes_scraped_total{runtime="host"}` | `proc_processes_scraped{runtime=<actual>}` | v2 only | v1 alias kept; label value changes to the true runtime (this was a bug, `F-16`) |
| `proc_process_top_disk_read_bytes` (gauge) | same name, **counter** type in v1; `_total` suffix in v2 | type change only | queries without `rate()` are unaffected; `rate()` becomes correct |
| `ATOP_*` environment aliases | `PROC_*` / canonical names | yes, doc-only removal | already documented; no code path accepted them |
| `/health` | `/healthz` | no | alias retained |
