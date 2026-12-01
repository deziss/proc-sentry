# AGENTS.md

House rules for anyone (human or AI) working in this repository.

## Non-negotiable project rules

- **Metric names and labels are a compatibility contract.** The exact set of
  (metric family, label names) pairs is pinned by `v1Golden` in `collector/schema_test.go`, and
  the cardinality budget by `TestCardinalityBudget` in `collector/bench_test.go`. The Grafana
  dashboard in this repo and every downstream alert rule group by those labels, so a failing
  schema test *is* a breaking change: it needs a major version bump and a note in
  [README.md § Metrics Exported](README.md#metrics-exported). Never change the default (`v1`)
  label shape — new label sets go behind `METRIC_SCHEMA=v2`.
- **The scrape path is read-only.** `Collect()` must not read `/proc` and must not write to any
  field reachable from the published snapshot. All `/proc` work belongs on the collection loop.
- **No new third-party runtime dependencies.** Only `prometheus/client_golang` and
  `prometheus/procfs`, plus the standard library.
- **Never push to a remote** unless explicitly asked; commit locally only.

## Commands

```bash
make check        # gofmt -l, go vet, tidy check, cross-builds, go test ./...
make contract     # metric schema, cardinality and doc-consistency gates
make test-race    # go test -race -cover ./...  -- Linux ONLY (see below)
make image        # container image, version-stamped
make manifest     # kubectl apply --dry-run=client against k8s-manifest.yaml
```

`go test -race` **cannot** run on Windows (`-race` requires cgo, unsupported on the windows/amd64
free-threaded runtime) and `GOOS=linux go test ./...` compiles there but cannot execute. The race
detector and real `/proc` behaviour are therefore verified by the Linux CI job
(`.github/workflows/ci.yml`) or a `golang` container. Tests must use the synthetic `/proc` fixtures
under `collector/testdata/proc` so they also run on Windows; only `Executable()` and
`FileDescriptorTargets()` tests may be gated with `runtime.GOOS == "linux"`.

## Releasing

Push a `v*` tag. `.github/workflows/release.yml` builds the multi-arch image to
`ghcr.io/deziss/proc-sentry`, attaches the `linux/amd64` image to the GitHub Release as a
`docker load` archive for air-gapped nodes, and writes the release notes from the commit log since
the previous tag. Version numbers are whatever the tag says — there is no version constant to bump.
See [DEPLOYMENT.md](DEPLOYMENT.md).
