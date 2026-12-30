package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/deziss/proc-sentry/collector"
	"github.com/deziss/proc-sentry/config"
	"github.com/deziss/proc-sentry/internal"
	"github.com/deziss/proc-sentry/internal/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// version/commit/date are overridden at build time with
// -ldflags "-X main.version=... -X main.commit=... -X main.date=...".
var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	// -healthprobe lets the container HEALTHCHECK / Docker healthcheck verify the
	// exporter without needing curl or wget inside the image.
	healthProbe := flag.Bool("healthprobe", false, "check a running exporter's /healthz and exit 0/1, then exit")
	readyProbe := flag.Bool("readyprobe", false, "check a running exporter's /readyz and exit 0/1, then exit")
	probeAddr := flag.String("probe-addr", "", "address for -healthprobe/-readyprobe (default: 127.0.0.1:$METRICS_PORT)")
	flag.Parse()

	if *healthProbe || *readyProbe {
		os.Exit(runProbe(*probeAddr, *readyProbe))
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	// Fail fast when /proc is unusable instead of starting and serving nothing.
	if err := validateProcFS(cfg.ProcFSPath); err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	collector.SetBuildInfo(version, commit, date)

	userMap := internal.NewUserMap(cfg.PasswdPath)

	pc, err := collector.NewProcCollector(cfg, userMap)
	if err != nil {
		log.Fatalf("Failed to initialize collector: %v", err)
	}

	// The collector describes and emits its own self-monitoring metrics, so nothing is
	// registered alongside it.
	prometheus.MustRegister(pc)

	log.Printf("Starting proc-sentry %s (%s, built %s) on :%s (TOP_N=%d, DiskIO=%v, Ports=%v, Schema=%s, PROCFS=%s, Interval=%s)",
		version, commit, date, cfg.Port, cfg.TopN, cfg.EnableDiskIO, cfg.EnablePorts, cfg.MetricSchema, cfg.ProcFSPath, cfg.UpdateInterval)

	// Start the background collection loop.
	stop := make(chan struct{})
	go pc.Run(stop)

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	// One Health() read per request: calling it twice (as an earlier version did) can
	// report an age from one pass against a failure count from another.
	mux.Handle("/healthz", pc.ProbeHandler(false))
	// Kept as an alias so existing probe configurations keep working.
	mux.Handle("/health", pc.ProbeHandler(false))
	mux.Handle("/readyz", pc.ProbeHandler(true))
	// The read-only MCP endpoint is served only when MCP_TOKEN is set. This port is plain
	// HTTP on every interface by default, so the token crosses the network in cleartext.
	if cfg.MCPToken != "" {
		h, err := mcp.New(pc, cfg.MCPToken, version)
		if err != nil {
			log.Fatalf("Configuration error: %v", err)
		}
		mux.Handle("/mcp", h)
		log.Printf("MCP endpoint enabled at /mcp on :%s (read-only). The port is plain HTTP, so keep it private or front it with TLS.", cfg.Port)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><head><title>proc-sentry</title></head><body>`+
			`<h1>proc-sentry</h1><a href="/metrics">metrics</a> · `+
			`<a href="/healthz">healthz</a> · <a href="/readyz">readyz</a></body></html>`)
	})

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Graceful shutdown: honour SIGTERM/SIGINT, drain in-flight scrapes, then exit.
	// Buffered so a second signal delivered while shutting down is not dropped, and the
	// loop below stops the collector exactly once.
	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	shuttingDown := false
	go func() {
		for sig := range sigChan {
			if shuttingDown {
				log.Printf("Received additional signal %v during shutdown, ignoring", sig)
				continue
			}
			shuttingDown = true
			log.Printf("Received signal %v, shutting down gracefully...", sig)

			close(stop)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := srv.Shutdown(ctx); err != nil {
				log.Printf("HTTP server shutdown error: %v", err)
			}
		}
	}()

	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatalf("Error starting server: %v", err)
	}

	log.Println("proc-sentry stopped")
}

// validateProcFS checks that path looks like a usable proc mount, so a misconfigured
// PROCFS_PATH is a loud startup failure rather than an exporter that serves nothing.
func validateProcFS(procPath string) error {
	if procPath == "" {
		return fmt.Errorf("PROCFS_PATH must not be empty")
	}
	if _, err := os.Stat(procPath); err != nil {
		return fmt.Errorf("PROCFS_PATH %q is not a usable procfs mount: %w", procPath, err)
	}
	if _, err := os.Stat(filepath.Join(procPath, "stat")); err != nil {
		return fmt.Errorf("PROCFS_PATH %q is not a usable procfs mount (no readable stat file): %w", procPath, err)
	}
	return nil
}

func runProbe(addr string, ready bool) int {
	if addr == "" {
		port := os.Getenv("METRICS_PORT")
		if port == "" {
			port = "9105"
		}
		addr = net.JoinHostPort("127.0.0.1", port)
	}

	path := "/healthz"
	if ready {
		path = "/readyz"
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr + path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "probe %s failed: %v\n", path, err)
		return 1
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "probe %s returned %s\n", path, resp.Status)
		return 1
	}
	return 0
}
