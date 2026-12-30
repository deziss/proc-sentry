package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// MetricSchema selects the emitted label shape.
type MetricSchema string

const (
	// SchemaV1 is today's shape: identity plus rank, ports and full path as labels. It
	// is the default so existing Grafana dashboards keep working.
	SchemaV1 MetricSchema = "v1"
	// SchemaV2 is schema-stable: top-N series carry only {pid, hostname}, and the
	// volatile attributes move to proc_process_info. It creates no new series when a
	// process changes rank or opens another listener.
	SchemaV2 MetricSchema = "v2"
)

type Config struct {
	Port           string
	TopN           int
	UpdateInterval time.Duration
	EnableDiskIO   bool
	EnablePorts    bool
	ProcFSPath     string
	PasswdPath     string
	Hostname       string

	// MetricSchema is "v1" (default, dashboard-compatible) or "v2".
	MetricSchema MetricSchema

	// PortResolveBudget bounds the time spent resolving listening ports per collection
	// pass. Port resolution reads /proc/<pid>/fd, which is unbounded work on processes
	// holding many descriptors, so it must not be able to stall the loop.
	PortResolveBudget time.Duration

	// LivenessFailures is how many consecutive collection failures make the process
	// unready/unlive.
	LivenessFailures int

	// LivenessStallTimeout is how long the collection loop may go without *starting* a
	// pass before the process is considered unlive. Counting failures is not enough: a
	// pass that blocks forever (a readlink on a hung NFS/FUSE mount is the classic)
	// never returns, so it never counts as a failure and the ticker never fires again.
	// Without this term such a process serves stale metrics with a 200 health check
	// forever and is never restarted.
	LivenessStallTimeout time.Duration

	// MCPToken enables the read-only /mcp endpoint when set. Empty means there is no
	// endpoint. It is never logged.
	MCPToken string
}

// ReadinessTimeout is how long a snapshot may go without being replaced before the
// exporter reports itself not-ready.
func (c *Config) ReadinessTimeout() time.Duration {
	return 3 * c.UpdateInterval
}

// StallTimeout is the effective LivenessStallTimeout. Zero means "derive it", which is
// ten intervals: about twice the readiness window, so an exporter is first pulled from
// the Service for being slow (readiness) and only restarted if the loop stays wedged
// (liveness). The gap matters because a large node with tens of thousands of processes
// can legitimately take several intervals per pass without being broken.
func (c *Config) StallTimeout() time.Duration {
	if c.LivenessStallTimeout > 0 {
		return c.LivenessStallTimeout
	}
	return 10 * c.UpdateInterval
}

func Load() (*Config, error) {
	cfg := &Config{
		Port:              "9105",
		TopN:              40,
		UpdateInterval:    5 * time.Second,
		EnableDiskIO:      true,
		EnablePorts:       true,
		ProcFSPath:        "/proc",
		PasswdPath:        "/etc/passwd",
		MetricSchema:      SchemaV1,
		PortResolveBudget: 500 * time.Millisecond,
		LivenessFailures:  3,
		// Zero means "derive from SCRAPE_INTERVAL" (see StallTimeout).
		LivenessStallTimeout: 0,
	}

	if v := os.Getenv("METRICS_PORT"); v != "" {
		port, err := strconv.Atoi(v)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("METRICS_PORT must be a TCP port between 1 and 65535, got %q", v)
		}
		cfg.Port = v
	}

	if v := os.Getenv("TOP_N"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("invalid TOP_N value %q: %w", v, err)
		}
		if n < 1 || n > 500 {
			return nil, fmt.Errorf("TOP_N must be between 1 and 500, got %d", n)
		}
		cfg.TopN = n
	}

	if v := os.Getenv("SCRAPE_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("invalid SCRAPE_INTERVAL %q: %w", v, err)
		}
		if d < 1*time.Second || d > 5*time.Minute {
			return nil, fmt.Errorf("SCRAPE_INTERVAL must be between 1s and 5m, got %s", d)
		}
		cfg.UpdateInterval = d
	}

	// Booleans are parsed with strconv.ParseBool so that "0", "no", "off" and "FALSE"
	// all mean false. Previously only the exact string "false" disabled these, so any
	// other spelling silently left the feature enabled — and the silently-enabled
	// direction is the expensive one (per-file-descriptor reads).
	if v := os.Getenv("ENABLE_DISK_IO"); v != "" {
		b, err := parseBool("ENABLE_DISK_IO", v)
		if err != nil {
			return nil, err
		}
		cfg.EnableDiskIO = b
	}

	if v := os.Getenv("ENABLE_PORTS"); v != "" {
		b, err := parseBool("ENABLE_PORTS", v)
		if err != nil {
			return nil, err
		}
		cfg.EnablePorts = b
	}

	if v := os.Getenv("PROCFS_PATH"); v != "" {
		cfg.ProcFSPath = v
	}

	if v := os.Getenv("PASSWD_PATH"); v != "" {
		cfg.PasswdPath = v
	}

	if v := os.Getenv("METRIC_SCHEMA"); v != "" {
		s := MetricSchema(strings.ToLower(strings.TrimSpace(v)))
		if s != SchemaV1 && s != SchemaV2 {
			return nil, fmt.Errorf("METRIC_SCHEMA must be %q or %q, got %q", SchemaV1, SchemaV2, v)
		}
		cfg.MetricSchema = s
	}

	if v := os.Getenv("PORT_RESOLVE_BUDGET"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("invalid PORT_RESOLVE_BUDGET %q: %w", v, err)
		}
		if d < 10*time.Millisecond || d > 5*time.Second {
			return nil, fmt.Errorf("PORT_RESOLVE_BUDGET must be between 10ms and 5s, got %s", d)
		}
		cfg.PortResolveBudget = d
	}

	if v := os.Getenv("LIVENESS_FAILURE_THRESHOLD"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("invalid LIVENESS_FAILURE_THRESHOLD %q: %w", v, err)
		}
		if n < 1 || n > 100 {
			return nil, fmt.Errorf("LIVENESS_FAILURE_THRESHOLD must be between 1 and 100, got %d", n)
		}
		cfg.LivenessFailures = n
	}

	if v := os.Getenv("LIVENESS_STALL_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("invalid LIVENESS_STALL_TIMEOUT %q: %w", v, err)
		}
		// 0 keeps the derived default (6 x SCRAPE_INTERVAL) rather than disabling the
		// check: a loop that never starts a pass must always be detectable.
		if d != 0 && (d < 1*time.Second || d > 30*time.Minute) {
			return nil, fmt.Errorf("LIVENESS_STALL_TIMEOUT must be 0 (derived) or between 1s and 30m, got %s", d)
		}
		cfg.LivenessStallTimeout = d
	}

	if v := strings.TrimSpace(os.Getenv("MCP_TOKEN")); v != "" {
		if len(v) < minMCPTokenLen {
			return nil, fmt.Errorf("MCP_TOKEN must be at least %d characters; generate one with: openssl rand -hex 32", minMCPTokenLen)
		}
		cfg.MCPToken = v
	}

	if v := os.Getenv("PROC_HOSTNAME"); v != "" {
		cfg.Hostname = v
	} else {
		h, err := os.Hostname()
		if err != nil || strings.TrimSpace(h) == "" {
			// A placeholder shared by every node would merge all nodes onto one time
			// series, so make the problem loud instead of quiet.
			return nil, fmt.Errorf("could not determine a hostname for the hostname label; set PROC_HOSTNAME explicitly (os.Hostname failed: %v)", err)
		}
		cfg.Hostname = h
	}

	return cfg, nil
}

// minMCPTokenLen is the shortest MCP_TOKEN accepted. The token is the only thing standing
// between the network and the process list, so a short one is refused rather than warned about.
const minMCPTokenLen = 32

func parseBool(name, v string) (bool, error) {
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean (true/false, 1/0, yes/no, on/off), got %q", name, v)
	}
	return b, nil
}
