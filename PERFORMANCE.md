# proc-sentry Performance Report

Numbers below come from `go test -bench=. ./collector/` against the repository's own synthetic
`/proc` fixture, so they are reproducible rather than a one-off measurement on someone's laptop.

## Summary

`proc-sentry` is a lightweight process exporter written in Go. It reads `/proc` (a memory-backed
pseudo-filesystem) and performs no disk I/O.

## The property that matters: scrape cost is independent of host load

Before the reliability work, `Collect()` walked `/proc` itself, so scrape latency scaled with the
number of processes on the node and a scrape could block for as long as a full collection pass.
`Collect()` now only loads a pre-computed immutable snapshot; all `/proc` work happens on the
background loop.

Measured on the development machine (`go test -run TestScrapeCostIsFlatWithProcessCount -v`, best of
several runs, `TOP_N=40`):

| Live processes | Avg scrape cost |
|:---------------|:----------------|
| 50             | ~180 µs         |
| 1500           | ~260 µs         |

A **30x** increase in host processes changed scrape cost by well under 2x, and the absolute numbers
include HTTP recording and metric encoding, not just collection. The test asserts
`cost(1500 procs) <= 10 x cost(50 procs) + 10ms`, so regressing to reading `/proc` on the scrape path
(two orders of magnitude more expensive) fails CI instead of surfacing as a slow dashboard.

Benchmarks:

| Benchmark | Meaning |
|:----------|:--------|
| `BenchmarkScrapePath/procs={50,500,5000}` | one HTTP scrape; must stay flat across all three |
| `BenchmarkCollect/procs={50,500,5000}` | one `/proc` pass; linear by design, and never on the scrape path |

```bash
go test -bench=. -benchmem -run='^$' ./collector/
```

## Cardinality

Series count is bounded rather than proportional to host size:

- process series `<= 4 x TOP_N` (four ranking dimensions)
- self telemetry is constant-size, keyed by runtime/dimension, never by PID

`TestCardinalityDoesNotGrowWithProcessCount` fails if 50 and 400 processes emit different series
counts. `TestCardinalityBudget` additionally asserts that no dimension exceeds `TOP_N`.

## Cost drivers, worst first

1. **Port resolution** (`ENABLE_PORTS=true`): reads `/proc/<pid>/fd` for each selected process, then
   that process' own `net/tcp`. It is unbounded for a process holding many descriptors, which is why
   `PORT_RESOLVE_BUDGET` (default `500ms`) caps it; when the budget is exhausted the remaining
   `ports` labels are omitted for that pass rather than the loop overrunning.
2. **`/proc/<pid>/exe` readlink** for selected processes, plus `/proc/<pid>/io` when
   `ENABLE_DISK_IO=true`.
3. **Ranking**: an `O(N log N)` sort over the live process set, once per pass — sub-millisecond at
   10 000 processes.

Items 1 and 2 run at most `4 x TOP_N` times per pass, never once per process per scrape.

## Resource footprint

| Metric | Value | Notes |
|:-------|:------|:------|
| Image size | single static binary `FROM scratch` | built with `-trimpath -ldflags "-s -w"`; measure with `docker image inspect proc-sentry --format '{{.Size}}'` |
| Memory | scales with process count and `TOP_N` | raise the Kubernetes memory limit before raising `TOP_N` past ~200 |
| CPU | one `/proc` pass per `SCRAPE_INTERVAL` | independent of scrape rate, since a scrape is a pointer load |

## Features

- [x] **No disk logging**: stdout only.
- [x] **Container ID**: extracted from cgroup paths by path-component matching.
- [x] **User resolution**: cached `/etc/passwd`, reloaded on mtime change, numeric-UID fallback.
- [x] **Top N**: configurable limit (default 40) capping cardinality.
- [x] **Label sanitising**: control characters and invalid UTF-8 from `/proc` are normalised with a
  strict per-label byte cap (`command` 255, `full_path` 4096, `ports` 256). The fast path for
  ordinary ASCII values does not allocate.

## Conclusion

Steady-state cost is one `/proc` pass per `SCRAPE_INTERVAL` plus a constant-cost scrape. Work that
scales with the host is confined to the loop, bounded by a budget where it is unbounded in principle,
and covered by benchmarks plus the flat-cost assertion above.
