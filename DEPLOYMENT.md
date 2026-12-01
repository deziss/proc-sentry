# Proc-Sentry Deployment Guide

Proc-Sentry is designed to be lightweight and easy to deploy in any Linux container environment.

## 1. Prerequisites

- **Host OS**: Linux
- **Privileges**: Access to `/proc` is required. In Docker/K8s, this usually means mounting the host's `/proc` directory.
- **Capabilities**: `SYS_PTRACE` lets the exporter resolve `/proc/<pid>/exe` and `/proc/<pid>/fd` for *other users'* processes. It is **not** required to start or to serve metrics: without it, exec paths and port attribution are simply omitted rather than failing the scrape. Drop it if your Pod Security policy forbids it.
- **AppArmor**: On Ubuntu/Debian systems with AppArmor enabled, add `--security-opt apparmor=unconfined` if `SYS_PTRACE` is blocked. It is unnecessary when running without `SYS_PTRACE`, so prefer omitting it — `apparmor=unconfined` disables a real control.

## 2. Quick Start (Docker)

To run Proc-Sentry immediately with default settings:

```bash
docker run -d \
  --name proc-sentry \
  --restart always \
  --read-only \
  --pid host \
  --cap-add=SYS_PTRACE \
  -v /proc:/host/proc:ro \
  -v /sys/fs/cgroup:/sys/fs/cgroup:ro \
  -v /etc/passwd:/etc/passwd:ro \
  -p 9105:9105 \
  -e PROCFS_PATH=/host/proc \
  -e PASSWD_PATH=/etc/passwd \
  ghcr.io/deziss/proc-sentry:v1.0.0
```

> **Note on `/proc`**: We mount the host's `/proc` to `/host/proc` inside the container and set `PROCFS_PATH=/host/proc`. This is the most compatible way to run on systems with strict AppArmor policies or Read-Only filesystems, preventing permission errors.

> **Note on `--pid host`**: The bind-mounted `/host/proc` is what the exporter reads, so metrics work without `--pid host`. Add it when you also want the container's *own* process namespace to match the host's (useful when debugging why a PID is missing).

Verify it is healthy — the image is `scratch`, so the probe is the exporter binary:

```bash
docker exec proc-sentry /proc-sentry -healthprobe && echo live
docker exec proc-sentry /proc-sentry -readyprobe  && echo ready
curl -fsS localhost:9105/readyz
```

## 3. Docker Compose

For a more persistent setup, use `docker-compose.yml`.

### Configuration

Create a `docker-compose.yml` file:

The repository ships a `docker-compose.yml` with a healthcheck, resource limits and least-privilege
defaults. The minimum useful file is:

```yaml
services:
  proc-sentry:
    image: ghcr.io/deziss/proc-sentry:v1.0.0
    container_name: proc-sentry
    restart: unless-stopped
    read_only: true
    pid: host
    cap_add:
      - SYS_PTRACE
    volumes:
      - /proc:/host/proc:ro # Monitor Host Processes
      - /sys/fs/cgroup:/sys/fs/cgroup:ro # Container ID detection
      - /etc/passwd:/etc/passwd:ro # User resolution
    environment:
      - PROCFS_PATH=/host/proc
      - PASSWD_PATH=/etc/passwd
      - TOP_N=40
      - ENABLE_DISK_IO=true
      - ENABLE_PORTS=false
    ports:
      - "9105:9105"
    healthcheck:
      test: ["CMD", "/proc-sentry", "-healthprobe"]
      interval: 30s
      timeout: 5s
      retries: 3
```

Start the service:

```bash
docker compose up -d --build
```

> `ENABLE_PORTS=false` is the recommended default. Port resolution walks `/proc/<pid>/fd` for every
> selected process, which is the single most expensive part of a collection pass. Turn it on only if
> you actually alert on the `ports` label, and keep `PORT_RESOLVE_BUDGET` bounded so it cannot stall
> the loop.

## 4. Kubernetes

A `DaemonSet` is recommended to ensure `proc-sentry` runs on every node in your cluster.

### Apply Manifests

Use the included `k8s-manifest.yaml`:

```bash
kubectl apply -f k8s-manifest.yaml
```

This creates:

- A `DaemonSet` named `proc-sentry` in the `monitoring` namespace.
- A `Service` exposing port `9105`.
- A `ServiceAccount` with `automountServiceAccountToken: false` (the exporter needs no API access).
- A `ServiceMonitor` for Prometheus Operator users; delete it if the CRD is not installed.

### Key Kubernetes Configurations

- **`hostPID: true`**: Crucial for visibility into all processes on the node.
- **`readOnlyRootFilesystem: true`**, `runAsNonRoot: 65534`, `capabilities.drop: ["ALL"]`: the
  exporter only reads `/proc`, so it needs none of the usual privileged-exporter permissions beyond
  the optional `SYS_PTRACE`.
- **`PROCFS_PATH`**: Configured to `/host/proc`.
- **Probes**: `startupProbe`/`readinessProbe`/`livenessProbe` exec `/proc-sentry -readyprobe` and
  `-healthprobe`. The image is `scratch`, so there is no shell for an `httpGet`-style probe to run —
  the binary probes itself and exits 0/1.
- **`hostNetwork` is deliberately off.** Scrape over the pod IP via the `prometheus.io/*`
  annotations or the `ServiceMonitor`. Enable `hostNetwork` only if you must scrape by node address.

### Readiness vs liveness

`/readyz` fails when the newest snapshot is older than `3 x SCRAPE_INTERVAL`, so a slow collection
loop is pulled out of the Service endpoints instead of serving stale metrics indefinitely.

`/healthz` fails on either of two independent conditions:

1. `LIVENESS_FAILURE_THRESHOLD` consecutive passes that *finished with an error*, or
2. no pass having *started* within `LIVENESS_STALL_TIMEOUT` (default `0s`, which derives
   `10 x SCRAPE_INTERVAL`).

Condition 2 exists because a pass blocked in an uninterruptible kernel read — typically a `readlink`
on a hung NFS or FUSE mount — never returns. It is never counted as a failure, the loop's ticker
never fires again, and a counter-only liveness check reports the process as healthy forever while its
metrics sit frozen. Liveness instead watches a heartbeat stamped when each pass *starts*
(`proc_exporter_loop_heartbeat_seconds`, surfaced as `proc_exporter_loop_stalled`).

The stall window is deliberately ~3x the readiness window. A merely slow exporter is removed from the
Service first; only an exporter that stays wedged is restarted. Setting `LIVENESS_STALL_TIMEOUT` close
to `3 x SCRAPE_INTERVAL` makes a large node crash-loop the whole DaemonSet.

Keep `SCRAPE_INTERVAL <= Prometheus scrape_interval / 2` or readiness will flap.

With the shipped defaults (`SCRAPE_INTERVAL=5s`, readiness `periodSeconds: 10` /
`failureThreshold: 2`, liveness `periodSeconds: 30` / `failureThreshold: 4`), a genuine wedge leaves
the Service after roughly `15s..35s` and is restarted after roughly `50s..170s`.

### Rollout

Images are published to `ghcr.io/deziss/proc-sentry` by `.github/workflows/release.yml` on every
`v*` tag. Each release pushes these tags:

| Tag | Example | Use |
|:----|:--------|:----|
| `v1.0.0` | `ghcr.io/deziss/proc-sentry:v1.0.0` | **Pin this.** Immutable, per-release. |
| `latest` | `ghcr.io/deziss/proc-sentry:latest` | Newest release; convenient, not reproducible. |

`ghcr.io` is the canonical registry. The published manifests in this repository already reference a
pinned version, so `kubectl apply -f k8s-manifest.yaml` pulls exactly the build the manifest was
tested with. If you mirror the image elsewhere, keep the version tag.

Do not run `latest` with `imagePullPolicy: Always` in production: it makes it impossible to tell
which build a node is running, which defeats `proc_exporter_build_info`, and it can roll every node
onto a new image during a rollout you did not schedule. With a pinned tag, leave
`imagePullPolicy: IfNotPresent`.

### Air-gapped nodes

Each release also attaches the `linux/amd64` image to the GitHub Release as a `docker load` archive
plus a SHA-256 checksum file, for nodes that cannot reach `ghcr.io`:

```bash
curl -LO https://github.com/deziss/proc-sentry/releases/download/v1.0.0/proc-sentry_1.0.0_linux-amd64.tar
curl -LO https://github.com/deziss/proc-sentry/releases/download/v1.0.0/proc-sentry_1.0.0_checksums.txt
sha256sum -c proc-sentry_1.0.0_checksums.txt
docker load -i proc-sentry_1.0.0_linux-amd64.tar
```

`docker load` restores the tag `ghcr.io/deziss/proc-sentry:v1.0.0`, so the published manifests apply
unchanged. The archive is exported from the published image by digest, not rebuilt, so it is the same
image a `docker pull` would give you. Only amd64 ships as a file; pull `arm64` from the registry.

## 5. Configuration Reference

The exporter is configured entirely via environment variables.

The authoritative table lives in [README.md](README.md#configuration) and is enforced by
`config.TestReadmeDocumentsEveryEnvVar`, which fails CI if a variable is read by `config.Load` without
being documented or if a documented default drifts from the code. Deployment-relevant rows:

| Variable          | Default         | Notes for deployment                                                    |
| :---------------- | :-------------- | :----------------------------------------------------------------------- |
| `TOP_N`           | `40`            | Series count is `4 x TOP_N`; raise the memory limit before raising this. |
| `SCRAPE_INTERVAL` | `5s`            | Keep `<= Prometheus scrape_interval / 2` or `/readyz` flaps.             |
| `ENABLE_PORTS`    | `true`          | Recommend `false`; costs a `/proc/<pid>/fd` scan per selected process.   |
| `PROCFS_PATH`     | `/proc`         | `/host/proc` when bind-mounting the host's procfs.                       |
| `PASSWD_PATH`     | `/etc/passwd`   | Missing file is non-fatal; `user` falls back to the numeric UID.         |
| `PORT_RESOLVE_BUDGET` | `500ms`     | Bounds port resolution so it cannot stall the collection loop.           |
| `LIVENESS_FAILURE_THRESHOLD` | `3`  | Consecutive failed passes before `/healthz` fails.                       |
| `LIVENESS_STALL_TIMEOUT` | `0s` (= `10 x SCRAPE_INTERVAL`) | Also fails `/healthz` when no pass has started. Keep well above `3 x SCRAPE_INTERVAL`. |
| `METRIC_SCHEMA`   | `v1`            | `v2` is opt-in and reduces label churn; both label sets are pinned by `collector/schema_test.go`. |
| `PROC_HOSTNAME`   | `os.Hostname()` | Set from `fieldRef: spec.nodeName` in Kubernetes.                        |
| `METRICS_PORT`    | `9105`          | Also used as the default `-probe-addr` port.                             |

**Validation**: Invalid environment variable values (e.g., `TOP_N=abc`, `TOP_N=0`, `SCRAPE_INTERVAL=10m`, `METRICS_PORT=99999`) cause a startup failure naming the offending variable. A failed startup with a CrashLoopBackOff is preferable to an exporter silently running with wrong limits.

**Graceful Shutdown**: Proc-Sentry honors `SIGTERM` and `SIGINT`. It stops the collection loop, drains in-flight HTTP requests (5s timeout), then exits cleanly. Signal handling is buffered (one in-flight signal, one pending slot), so a second `SIGINT` during shutdown cannot corrupt the shutdown sequence.

## 6. Prometheus Integration

Add the following job to your `prometheus.yml`:

```yaml
scrape_configs:
  - job_name: "proc-sentry"
    static_configs:
      - targets: ["<YOUR_HOST_IP>:9105"]
    # Or use kubernetes_sd_configs if deploying on K8s
```

## 7. Grafana Dashboard

A comprehensive Grafana dashboard is included (`grafana_dashboard.json`).

1. Open Grafana.
2. Go to **Dashboards** -> **Import**.
3. Upload `grafana_dashboard.json`.
4. Select your Prometheus datasource.

## 8. Troubleshooting

**Error: `apparmor="DENIED" operation="ptrace"`**  
This is the most common issue on Ubuntu/Debian systems. Docker's default AppArmor profile blocks ptrace even with `SYS_PTRACE` capability.  
**Fix**: Add `--security-opt apparmor=unconfined` to your `docker run` command, or `security_opt: - apparmor=unconfined` in your `docker-compose.yml`.

```
audit: type=1400 apparmor="DENIED" operation="ptrace" profile="docker-default" ...
```

**Error: `permission denied` accessing `/proc/[pid]/*`**  
Ensure you are mounting the host's `/proc` to `/host/proc:ro` and setting `PROCFS_PATH=/host/proc`.

**Error: `read-only file system`**  
This is expected if you mounted volumes `:ro`. The application is designed to run with a read-only root file system. It writes no files.
