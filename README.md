# Proc-Sentry

**Proc-Sentry** is a specialized, lightweight Prometheus exporter designed to monitor the **Top N** resource-consuming processes on Linux systems. It is built for performance, efficiency, and container awareness.

## Purpose

Standard exporters like `node_exporter` provide great system-level metrics but lack granular process details. Conversely, exporters that track _every_ process often suffer from "cardinality explosions" in Prometheus, consuming massive amounts of storage and memory.

**Proc-Sentry bridges this gap.** It intelligently scans all processes but only exports metrics for the top consumers of CPU, Memory, and Disk I/O. This gives you deep visibility into what's actually slowing down your node, without the overhead of monitoring thousands of idle processes.

## Benefits

- **Ultra Lightweight**: Written in Go, deployed as a static binary in a scratch-based Docker image (~12MB).
- **Low Overhead**: Uses ~8MB RAM and negligible CPU. Zero Disk I/O impact.
- **Container Aware**: Automatically detects `container_id` for processes running in Docker, Containerd, or Kubernetes (Cgroups v1 & v2).
- **User Context**: Resolves numeric UIDs to human-readable usernames (e.g., `root`, `nginx`, `postgres`).
- **Secure**: Capabilities-aware (`SYS_PTRACE`), read-only root filesystem, and AppArmor compatible.
- **Cardinality Controlled**: Uses a "Sort-Then-Select" union strategy across 4 dimensions (CPU, Memory, Disk Read, Disk Write), capping at `4 * TOP_N` unique time series.

## Metrics Exported

| Metric | Description | Labels |
|:-------|:------------|:-------|
| `proc_process_top_cpu_percent` | CPU usage percentage (per-core scale, 100% = 1 core) | pid, user, command, runtime, rank, hostname, container_id, ports, full_path |
| `proc_process_top_memory_bytes` | RSS memory in bytes | _(same)_ |
| `proc_process_top_disk_read_bytes` | Cumulative disk read bytes | _(same)_ |
| `proc_process_top_disk_write_bytes` | Cumulative disk write bytes | _(same)_ |
| `proc_scrape_duration_seconds` | Histogram of collection duration | |
| `proc_scrape_errors_total` | Counter of collection errors | |
| `proc_scrape_panics_total` | Counter of recovered panics | |
| `proc_processes_scraped_total` | Total processes seen per scrape | runtime |

## Architecture

```
                    +--------------+
                    |   /metrics   |  <-- Prometheus scrapes here
                    |   (HTTP)     |
                    +------+-------+
                           |
               prometheus.Collector interface
               (builds metrics on-demand from snapshot)
                           |
                    +------+-------+
                    |  Collector   |  <-- Background goroutine (every SCRAPE_INTERVAL)
                    |   Loop       |
                    +------+-------+
                           |
          +----------------+----------------+
          |                |                |
   +-----------+    +-----------+    +-----------+
   | ReadProc  |    | Top-N     |    | Port      |
   | /proc/pid |    | Selection |    | Resolve   |
   | stat,io,  |    | Union of  |    | (winners  |
   | cgroup    |    | 4 dims    |    |  only)    |
   +-----------+    +-----------+    +-----------+
```

1. **Background Collection**: A goroutine scans `/proc` at a configurable interval (default: 5s).
2. **Process Reading**: Reads `stat` (CPU ticks), `status` (UID/memory), `io` (disk), `cgroup` (container), and `exe` (full path) for all processes.
3. **CPU Delta Accounting**: Computes per-process CPU% using tick deltas against system-wide CPU time, scaled by core count to match `top` output.
4. **Top-N Selection**: Sorts 4 independent lists (CPU, Memory, DiskRead, DiskWrite) and takes the union of top N from each. At most `4 * TOP_N` unique processes.
5. **Port Resolution**: Scans `/proc/[pid]/net/tcp[6]` and matches socket inodes to file descriptors, **only for winner processes** to avoid expensive full-system scans.
6. **Metric Emission**: Implements the `prometheus.Collector` interface. Metrics are built on-demand during Prometheus scrapes from a read-locked snapshot, avoiding race conditions.

## Project Structure

```
proc-sentry/
├── main.go                  # Entry point, HTTP server, graceful shutdown
├── config/
│   └── config.go            # Environment variable parsing and validation
├── collector/
│   ├── collector.go          # Background loop, prometheus.Collector interface
│   ├── procsource.go         # Injectable /proc seam (real fs vs test fixture)
│   ├── snapshot.go           # Immutable snapshot + deterministic Top-N ranking
│   ├── cpu.go                # PID+starttime tick ledger, CPU delta math
│   ├── sanitize.go           # Label sanitising + byte caps
│   ├── logging.go            # Per-class log throttling
│   ├── process.go            # Process struct, /proc reading
│   ├── topn.go               # Top-N union selection algorithm
│   └── ports.go              # TCP port resolution via inode matching
├── container/
│   └── detect.go             # Cgroup parsing, runtime detection (docker/k8s/containerd)
├── internal/
│   ├── usermap.go            # UID resolution helpers
│   └── usermap_cache.go      # Reloadable /etc/passwd cache
├── cmd/
│   └── test-accuracy/
│       └── main.go           # CPU accuracy benchmark test
├── Dockerfile                # Multi-stage build (scratch runtime, ~12MB)
├── docker-compose.yml        # Docker Compose configuration
├── k8s-manifest.yaml         # Kubernetes DaemonSet + Service
└── grafana_dashboard.json    # Grafana dashboard
```

## MCP endpoint

With `MCP_TOKEN` set, the exporter also serves a read-only [Model Context Protocol](https://modelcontextprotocol.io) endpoint at `POST /mcp` on the metrics port, for agent hosts. It answers from the snapshot the collection loop already published, so a request never reads `/proc`.

Tools: `list_top_cpu_processes`, `list_top_memory_processes`, `list_top_disk_processes` (`direction`: `read` or `write`), `get_process` (by `pid`), `get_scan_summary`, and `get_exporter_health`. Each takes a `limit` (1-500, default 10) where a list is returned.

Connect with `Authorization: Bearer <MCP_TOKEN>` and check it by hand:

```sh
export MCP_TOKEN=$(openssl rand -hex 32)
curl -s http://127.0.0.1:9105/mcp \
  -H "Authorization: Bearer $MCP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_top_cpu_processes","arguments":{"limit":5}}}'
```

What it shows is what the metrics already show: the short process name (`command_name`, the same as the `command` label), the user, runtime, CPU, memory, disk counters, ports and exe path. Full command lines are never read or shown. Requests with a foreign `Origin` header get 403. Bodies are limited to 1 MiB. GET answers 405, and there is no event stream.

The metrics port is plain HTTP and listens on every interface by default, so the token travels in cleartext. Keep the port on a private network, or put a TLS-terminating proxy in front of it, before enabling the endpoint outside a trusted network.

## Configuration

The exporter is configured entirely via environment variables. Invalid values cause a startup failure with a clear error message.

Every variable is validated at startup: an invalid value exits non-zero with a message naming the variable, rather than silently falling back to a default.

| Variable | Default | Description |
|:---------|:--------|:------------|
| `TOP_N` | `40` | Top processes per metric dimension. Valid range: 1-500. |
| `SCRAPE_INTERVAL` | `5s` | Collection interval (Go duration format). Valid range: 1s-5m. |
| `ENABLE_DISK_IO` | `true` | Enable/disable disk read/write metrics. |
| `ENABLE_PORTS` | `true` | Enable/disable listening port resolution. Costs a `/proc/<pid>/fd` scan per selected process. |
| `PROCFS_PATH` | `/proc` | Path to `/proc` filesystem. Use `/host/proc` in containers. |
| `PROC_HOSTNAME` | `os.Hostname()` | Override the `hostname` label value. If the hostname cannot be determined and this is unset, startup fails rather than emitting a placeholder label. |
| `METRICS_PORT` | `9105` | Port to serve metrics on. Valid range: 1-65535. |
| `PASSWD_PATH` | `/etc/passwd` | Path to the passwd file used to map UIDs to user names. A missing file is not fatal: the `user` label falls back to the numeric UID. |
| `PORT_RESOLVE_BUDGET` | `500ms` | Time budget for port resolution per collection pass. Valid range: 10ms-5s. When exceeded, remaining `ports` labels are omitted for that pass and `proc_scrape_errors_total{stage="port_resolve"}` increments. |
| `LIVENESS_FAILURE_THRESHOLD` | `3` | Consecutive failed collection passes before `/healthz` reports unhealthy. Valid range: 1-100. `/readyz` is stricter and uses snapshot freshness (`3 x SCRAPE_INTERVAL`). |
| `LIVENESS_STALL_TIMEOUT` | `0s` | How long the collection loop may go without *starting* a pass before `/healthz` reports unhealthy. `0` derives it as `10 x SCRAPE_INTERVAL`; otherwise 1s-30m. This catches a pass blocked in an uninterruptible read (a hung NFS/FUSE mount is the usual cause), which never counts as a failure because it never returns. |
| `METRIC_SCHEMA` | `v1` | `v1` keeps the historic label set (`pid,user,command,runtime,rank,hostname,container_id,ports,full_path`). `v2` narrows value-metric labels to `pid,hostname` and moves volatile attributes to `proc_process_info`, so rank or listener changes stop creating new series. Both label sets are pinned by `collector/schema_test.go`. |
| `MCP_TOKEN` | unset | Enables the read-only `/mcp` endpoint (see [MCP endpoint](#mcp-endpoint)) when set. Must be at least 32 characters. Unset means there is no endpoint. Never logged. |

## Health & Readiness

| Endpoint | Meaning |
|:---------|:--------|
| `/metrics` | Prometheus metrics. Serving does **not** read `/proc`; it returns the snapshot published by the collection loop, so scrape cost is independent of host load. |
| `/healthz` | Liveness. Fails after `LIVENESS_FAILURE_THRESHOLD` consecutive failed collection passes **or** when the loop has not *started* a pass within `LIVENESS_STALL_TIMEOUT`. A transient `/proc` hiccup does not restart the pod; a wedged one does. |
| `/readyz` | Readiness. Also fails when the newest snapshot is older than `3 x SCRAPE_INTERVAL`, which is how a slow collection loop gets pulled out of the Service endpoints instead of serving stale metrics. |
| `/health` | Alias for `/healthz`, for clusters already configured against it. |

The two liveness conditions are independent because the causes are different. A pass that **fails** is counted; a pass that **blocks** (a `readlink` on a hung NFS or FUSE mount never returns) never finishes, so it is never counted as a failure, the loop's ticker never fires again, and a counter-based check alone would report the process as healthy forever while its metrics sit frozen. Liveness therefore watches a heartbeat stamped when each pass *starts*. Because the readiness window (`3 x SCRAPE_INTERVAL`) is well inside the stall window (`10 x SCRAPE_INTERVAL`), a merely slow exporter is pulled from the Service first and only restarted if it stays wedged.

Both probes answer with a small JSON body (`status`, `snapshot_age_seconds`, `consecutive_failures`, `sequence`, `loop_stalled`, `loop_stall_age_seconds`) so an operator can see *why* a probe failed. The container image is `scratch`, so probes exec the exporter itself:

```sh
proc-sentry -healthprobe                      # exit 0/1 from a live /healthz
proc-sentry -readyprobe -probe-addr 127.0.0.1:9105
```

Self-metrics worth alerting on:

| Metric | Suggested alert |
|:-------|:----------------|
| `proc_exporter_snapshot_age_seconds` | `> 3 * SCRAPE_INTERVAL` — the loop is behind |
| `proc_exporter_last_scrape_success` | `== 0` — last collection pass failed |
| `proc_exporter_consecutive_failures` | `>= 3` — repeated failures |
| `proc_exporter_cpu_delta_state{state="unavailable"}` | `== 1` — CPU withheld because the system clock or `/proc/stat` moved backwards (suspend/resume, VM migration) |
| `proc_exporter_loop_stalled` | `== 1` — the loop has not started a pass within `LIVENESS_STALL_TIMEOUT`. Usually a hung mount; the process should be restarted. Unlike `consecutive_failures`, this fires on a loop that is blocked rather than failing. |
| `time() - proc_exporter_loop_heartbeat_seconds` | `> 3 * SCRAPE_INTERVAL` — leading indicator of the above; trends up before liveness trips |
| `rate(proc_scrape_panics_total[5m]) > 0` | a panic was contained and counted |
| `rate(proc_scrape_errors_total{stage="port_resolve"}[5m]) > 0` | port resolution is regularly out of budget; raise `PORT_RESOLVE_BUDGET` or disable `ENABLE_PORTS`. The rate is the *number of processes* whose `ports` label was dropped, so a persistently over-budget exporter keeps firing rather than stepping once. |

Every `stage` value is emitted from startup with value `0`, so `absent()` and `rate()` over the family behave the same on a healthy exporter as on one that has errored.

### The `ports` label

| Value | Meaning |
|:------|:--------|
| `""` (empty) | the process has no listening sockets, **or** the exporter is not permitted to read `/proc/<pid>/fd` (it is owner-readable, so this is normal for a non-root exporter) |
| `"?"` | listeners could not be determined this pass — the budget ran out or the read failed |

The distinction matters in schema v1, where `ports` is part of series identity: reporting an unknown as empty would silently re-identify a listening process as a non-listening one for as long as the budget stayed exhausted, splitting its series in two. `?` is a real, stable value you can alert or filter on. Set `ENABLE_PORTS=false` to drop port resolution entirely, which also removes the per-process `/proc/<pid>/fd` walk from the collection path.

## Prometheus Configuration

Add the following to your `prometheus.yml`:

```yaml
scrape_configs:
  - job_name: "proc-sentry"
    scrape_interval: 15s
    static_configs:
      - targets: ["<YOUR_NODE_IP>:9105"]
```

For **Kubernetes**, use a `ServiceMonitor` if using the Prometheus Operator:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: proc-sentry
  labels:
    release: prometheus
spec:
  selector:
    matchLabels:
      app: proc-sentry
  endpoints:
    - port: metrics
```

## Grafana Dashboard

A professional dashboard covering CPU, Memory, Disk I/O, and Container linkage is included.

1. Download `grafana_dashboard.json` from this repository.
2. Open Grafana > **Dashboards** > **New** > **Import**.
3. Upload the JSON file.
4. Select your Prometheus datasource.

## Development

### Gates

`Makefile` wraps the checks CI runs. `make check` is the pre-commit gate
(`fmt-check`, `vet` for host and linux, `tidy-check`, `cross-build`, `test`); `make help` lists every
target. It needs a POSIX shell (Git Bash or WSL on Windows); `make test-race` is Linux-only because
`-race` requires cgo.

```bash
make check
make test-race   # Linux only
make contract    # metric contract + docs consistency + cardinality
make repro       # two --no-cache image builds must produce one image ID
```

`make repro` is slow by design: it runs two `--no-cache` builds, because a warm BuildKit cache reuses
the layer and would make the check pass without testing anything.

### Build

```bash
go build -o proc-sentry .
```

### Run Tests

```bash
go test ./... -v
```

### Run Locally

```bash
sudo ./proc-sentry
# or with custom config:
TOP_N=20 SCRAPE_INTERVAL=10s ./proc-sentry
```

### CPU Accuracy Benchmark

```bash
go build -o proc-sentry . && sudo ./proc-sentry &
sleep 2
go run ./cmd/test-accuracy/
```

## Troubleshooting

### 1. Verify Metrics Output

```bash
curl -s localhost:9105/metrics | grep "proc_process_top_cpu_percent" | sort -nr -k 2 | head -n 5
```

### 2. Compare with `ps` (CPU)

```bash
ps -eo pid,user,comm,%cpu --sort=-%cpu | head -n 6
```

### 3. Compare with `ps` (Memory)

```bash
ps -eo pid,user,comm,rss,%mem --sort=-%mem | head -n 6
```

_(Note: `ps` reports RSS in KB, while proc-sentry reports bytes)_

### 4. Check Container Logs

```bash
docker logs proc-sentry
```

_Expected: `Starting proc-sentry on :9105 (TOP_N=40, ...)`_

### 5. AppArmor Ptrace Denied

If you see `apparmor="DENIED" operation="ptrace"` in `dmesg` or `journalctl`, add `security_opt: - apparmor=unconfined` to your `docker-compose.yml`, or `--security-opt apparmor=unconfined` to `docker run`.

### 6. Health Check

```bash
curl -s localhost:9105/health
# Expected: {"status":"ok","snapshot_age_seconds":1.2,...}
# (HTTP 200 while healthy; 503 once the failure threshold or stall timeout trips)
```

## Deployment

Released images are published to **`ghcr.io/deziss/proc-sentry`** (multi-arch `linux/amd64`,
`linux/arm64`) and pull anonymously — no `docker login` required for a public package.

```bash
docker run -d --rm --pid host \
  -v /proc:/host/proc:ro -v /etc/passwd:/host/passwd:ro \
  -e PROCFS_PATH=/host/proc -e PASSWD_PATH=/host/passwd \
  -p 9105:9105 \
  ghcr.io/deziss/proc-sentry:v1.0.0
```

Pin the version tag rather than `latest` in production; see
[DEPLOYMENT.md § Rollout](DEPLOYMENT.md#rollout) for why.

Each release also attaches the `linux/amd64` image as a `docker load` archive with checksums, for
hosts that cannot reach `ghcr.io` — see
[DEPLOYMENT.md § Air-gapped nodes](DEPLOYMENT.md#air-gapped-nodes).

Full guides:

- [Docker Run](DEPLOYMENT.md#2-quick-start-docker)
- [Docker Compose](DEPLOYMENT.md#3-docker-compose)
- [Kubernetes (DaemonSet)](DEPLOYMENT.md#4-kubernetes) — `kubectl apply -f k8s-manifest.yaml`

## License

MIT — see [LICENSE](LICENSE).
