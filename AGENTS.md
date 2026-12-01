<!-- SPECKIT START -->
For additional context about technologies to be used, project structure,
shell commands, and other important information, read the current plan

**Current plan**: [specs/001-reliability-hardening/plan.md](specs/001-reliability-hardening/plan.md)
— reliability & robustness hardening (spec, research/defect register `F-01..F-24`, data model,
[metric contract](specs/001-reliability-hardening/contracts/metrics.md), and
[tasks.md](specs/001-reliability-hardening/tasks.md) checklist live in the same directory).

### Non-negotiable project rules

- **Metric contract is authoritative.** Every emitted metric/label must appear in
  `specs/001-reliability-hardening/contracts/metrics.md`. Do not add or rename a metric without
  updating it, and never change the default (`v1`) label shape in a way that breaks the shipped
  Grafana dashboard — corrected label sets go behind `METRIC_SCHEMA=v2`.
- **The scrape path is read-only.** `Collect()` must not read `/proc` and must not write to any field
  reachable from the published snapshot. All `/proc` work belongs on the collection loop.
- **No new third-party runtime dependencies.** Only `prometheus/client_golang` and
  `prometheus/procfs` (plus the standard library).
- **Never push to a remote** unless explicitly asked; commit locally only.

### Commands

```bash
make check        # gofmt -l, go vet, cross-builds, go test ./...   (runs on Windows/macOS too)
make test-race    # go test -race -cover ./...  -- Linux ONLY (see below)
make contract     # metric contract + config/doc consistency checks
```

`go test -race` **cannot** run on Windows (`-race requires cgo`; unsupported on the windows/amd64
free-threaded runtime) and `GOOS=linux go test ./...` compiles but cannot execute there. The race
detector and real `/proc` behaviour are therefore verified by the Linux CI job
(`.github/workflows/ci.yml`) or a `golang` container. Tests must use the synthetic `/proc` fixtures under
`collector/testdata/proc` so they also run on Windows; only `Executable()` and
`FileDescriptorTargets()` tests may be gated with `runtime.GOOS == "linux"`.
<!-- SPECKIT END -->
