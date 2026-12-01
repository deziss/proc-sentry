# Quickstart: Verifying the Hardening Work

**Feature**: `001-reliability-hardening` | **Date**: 2026-11-30

This is the command sequence a contributor or reviewer runs to prove the hardening claims. It is split by
host because **the exporter only runs on Linux and the race detector cannot run on Windows** (verified:
`-race requires cgo`; with CGO enabled, `-race is not supported on windows/amd64 free-threaded runtime`).

## 0. Prerequisites

| Need | Why | Check |
|------|-----|-------|
| Go ≥ 1.24.2 | `go.mod` | `go version` |
| Linux with `/proc` (container, VM, or node) | runtime, `-race`, real `/proc` semantics | `uname -s` |
| Docker or Podman | run the exporter + Linux test job from Windows | `docker info` |
| `go test -race` support | FR-001/SC-001 | fails on Windows by design — use the container below |

## 1. Fast loop on any host (format, vet, build, unit tests)

```powershell
# Windows / macOS dev host
cd C:\anshu\learn\proc-sentry
gofmt -l .                       # must print nothing
go vet ./...                     # must be silent
go build ./...                   # native build
$env:GOOS='linux'; $env:GOARCH='amd64'; go build ./...   # the real target
Remove-Item Env:GOOS,Env:GOARCH
go test ./...                    # fixture-based tests run everywhere
```

With the `Makefile` from Phase 0 this is just `make check`.

## 2. The real gate — tests with the race detector (Linux)

From Windows, run the Linux job in a container without installing anything else:

```powershell
docker run --rm -v ${PWD}:/src -w /src -e CGO_ENABLED=1 golang:1.24-alpine `
  sh -c "apk add --no-cache git gcc musl-dev && go test -race -cover ./..."
```

Expected: every package `ok`, no `WARNING: DATA RACE`, coverage reported. This single command is the
verification for SC-001 and, since Phase 4, the CI gate.

Or via `make`:

```bash
make test-race      # linux container wrapper
make cover          # -race -cover, prints per-package coverage
```

## 3. Prove the P0 fixes individually

### 3.1 No data race under concurrent scrapes (SC-001, `F-01`)

```bash
go test -race ./collector -run 'TestCollectConcurrent' -count=20
```

What it does: starts the collection loop against a fixture `/proc`, runs 8 goroutines calling
`Collect()` for 2,000 iterations with `ENABLE_PORTS=true`. Before the fix this reports a race on
`Process.Ports`.

### 3.2 A hostile process name cannot kill the exporter (SC-003, `F-02`/`F-03`)

```bash
go test ./collector -run 'TestCollectInvalidUTF8CommandSurvives' -v
```

Fixture `comm` contains `0xff 0xfe` bytes. Asserts `httptest`-driven `/metrics` returns **200**, the
label value is valid UTF-8, the process is still in the output, and
`proc_scrape_panics_total` did not increase (sanitisation handled it, not the recovery backstop).
Repeat with the recovery path forced to confirm a panic would have been contained:

```bash
go test ./collector -run 'TestCollectRecoversFromMetricBuildPanic' -v
```

### 3.3 CPU maths (SC-004/SC-005, `F-04`/`F-05`/`F-06`)

```bash
go test ./collector -run 'TestComputeCPUPercent' -v
```

Table cases: single-core burn ≈ 100%, multi-core scaling, guest time present (denominator must ignore
it), PID reused with a different `Starttime` (must be ≈ 0%, not inherited), `Δsys ≤ 0`
(`DeltaUnavailable`, no value), first observation (no value), non-finite result (filtered).

### 3.4 End-to-end against a fixture `/proc` on Linux

```bash
docker run --rm -v ${PWD}:/src -w /src -e CGO_ENABLED=1 golang:1.24-alpine `
  sh -c "apk add --no-cache git && go test -race ./collector -run TestExecutableAndFDTargets -v"
```

`TestExecutableAndFDTargets*` are the only tests gated on `runtime.GOOS == "linux"` (Windows forbids
unprivileged `os.Symlink`, verified: "A required privilege is not held by the client"), covering
`Executable()` and `FileDescriptorTargets()`.

## 4. Run the exporter against real `/proc`

```bash
# On a Linux node
go build -o proc-sentry .
sudo ./proc-sentry            # SYS_PTRACE needed for full_path and ports
curl -s localhost:9105/metrics | grep -E '^proc_(process_top|exporter|scrape)' | head -40
curl -s localhost:9105/healthz; echo
curl -s localhost:9105/readyz;  echo
```

Sanity checks:

```bash
# The exporter's own CPU vs top(1) for a controlled burn (SC-004)
sha256sum /dev/zero &                      # pegs one core
sleep 12
curl -s localhost:9105/metrics | grep proc_process_top_cpu_percent | sort -t'>' -k2 -rn | head -3

# CPU must be ~100 (per-core scale), not ~70 because guests ran, and not 5000 because of a bad delta
```

Against a fixture tree (no privileges, works in a container):

```bash
go test ./collector -run TestNothing # fixtures live in collector/testdata/proc
PROCFS_PATH=$PWD/collector/testdata/proc ./proc-sentry &
curl -s localhost:9105/readyz
```

## 5. Prove staleness detection (SC-006, `F-07`/`F-08`)

```bash
go test ./... -run 'TestReadyzStalenessTransition' -v
```

Asserts: `/readyz` is 503 before the first pass, 200 after, and returns to 503 once the loop stops for
more than `3 × SCRAPE_INTERVAL`, while `/healthz` stays 200 and `proc_exporter_snapshot_age_seconds`
increases monotonically.

Then prove Kubernetes would react:

```bash
kubectl apply --dry-run=client -f k8s-manifest.yaml
kubectl apply --dry-run=client -o jsonpath='{.spec.template.spec.containers[*].livenessProbe}' -f k8s-manifest.yaml
kubectl apply --dry-run=client -o jsonpath='{.spec.template.spec.containers[*].readinessProbe}' -f k8s-manifest.yaml
kubectl apply --dry-run=client -o jsonpath='{.spec.template.spec.containers[*].startupProbe}'   -f k8s-manifest.yaml
```

All three must be non-empty. Before this feature all three were absent.

## 6. Prove configuration fails loudly (SC-008, `F-09`/`F-10`)

```bash
go test ./config -run 'TestLoadBooleans|TestLoadRejectsBadValues' -v
```

Every value in `{0,1,true,false,yes,no,TRUE,FALSE,on,off,"",garbage}` either parses unambiguously or is
rejected with a message naming the variable **and** the received value.

Live check:

```bash
ENABLE_PORTS=0 ./proc-sentry; echo "exit=$?"
# expected: non-zero exit, message naming ENABLE_PORTS and "0"
METRICS_PORT=http ./proc-sentry; echo "exit=$?"
PROCFS_PATH=/nonexistent ./proc-sentry; echo "exit=$?"
```

Fleet-label check (must **not** print `hostname="my-host"`):

```bash
docker compose config | grep -i proc_hostname
curl -s localhost:9105/metrics | grep -o 'hostname="[^"]*"' | sort -u
```

## 7. Scrape cost (SC-007, `F-13`)

```bash
go test ./collector -run XXX -bench 'BenchmarkCollect' -benchtime 20x -count 5
```

Two fixture sizes (500 and 10,000 processes). Requirement: `Collect()` ns/op must not scale with process
count, and the benchmark asserts `Collect()` performs **zero** `/proc` reads (the fixture reader counts
calls). Expected order of magnitude after Phase 3: sub-millisecond at 10,000 processes; today's
port-resolution-in-`Collect()` is the thing that fails this.

## 8. Contract, docs and image (SC-009..SC-012)

```bash
go test ./... -run 'TestContractCompleteness|TestConfigDocumented|TestNoLegacyEnvAliases' -v

grep -rIn 'ATOP_' . --include='*.go' --include='*.md' --include='*.yml' --include='*.yaml' \
  --exclude-dir=specs --exclude-dir=.specify --exclude-dir=.git   # must be empty

go test ./... -run TestCardinalityBudget -v

# Reproducible image (SC-011): two builds from one commit ⇒ identical image ID.
# --no-cache is mandatory: with a warm BuildKit cache the second build reuses
# the first layer and the comparison passes without testing anything.
# --provenance/--sbom off because attestations are a separate, deliberately
# non-deterministic manifest wrapping the image.
for n in a b; do
  docker build --no-cache --provenance=false --sbom=false \
    --build-arg SOURCE_DATE_EPOCH=0 -t "ps:$n" .
done
docker image inspect --format='{{.Id}} {{join .RootFS.Layers ","}}' ps:a ps:b
# Both lines must match. RepoDigests is empty until push, so compare Id/Layers.
```

## 9. Fuzz targets (container ID detection, passwd parsing)

**Not implemented.** No `Fuzz*` functions exist in the repository yet, so these commands are the
planned shape, not a runnable gate. Adding them is a Phase 3 follow-up (see `tasks.md`). Until then
the seed corpus and crasher directory (`testdata/fuzz/`) do not exist either.

```bash
# Planned; currently errors with "no fuzz targets"
go test ./container -fuzz FuzzDetectFromPath -fuzztime 30s
go test ./internal  -fuzz FuzzParsePasswd   -fuzztime 30s
```

## 10. Full gate, in order

```bash
make check     # fmt-check + vet (host & linux) + tidy-check + cross-build + test
make test-race # go test -race -cover ./...  (Linux ONLY; needs cgo)
make contract  # metric contract + docs consistency + cardinality
make image     # docker build with version stamp
make manifest  # kubectl --dry-run=client
make help      # list all targets
```

CI (`.github/workflows/ci.yml`) runs the same set. If `make check` is green locally but CI is red, the
difference is almost certainly the Linux-only race and `/proc` jobs. On Windows, `make` needs a POSIX
shell (Git Bash or WSL); the individual `go` commands are documented per target if you prefer to run
them directly.
