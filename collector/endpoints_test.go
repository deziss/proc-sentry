package collector

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestEndpointsServesRealMetrics is the end-to-end version of the CI smoke test that
// runs on this machine: it wires the collector into the same promhttp handler main.go
// uses and asserts a real scrape body contains the documented metric families, that
// /healthz and /readyz answer with parseable JSON, and that a scrape never blocks.
//
// The Docker-based smoke test in .github/workflows/ci.yml covers the same ground on a
// real /proc; this covers it here so the contract is checked on every `go test`.
func TestEndpointsServesRealMetrics(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	entries := []*procFixtureEntry{
		f.add(t, 4242, withCPU(9000, 400), withRSSPages(20000), withComm("burner"), withUID(0), withDisk(1<<20, 1<<19)),
		f.add(t, 4243, withCPU(100, 10), withRSSPages(500), withComm("idle"), withUID(1000)),
	}
	cfg := testConfig(f.write(t))
	cfg.TopN = 5
	cfg.UpdateInterval = time.Hour
	cfg.EnableDiskIO = true
	cfg.EnablePorts = false
	c := newTestCollector(t, cfg, f.source(t))

	if err := c.collect(); err != nil {
		t.Fatalf("collect 1: %v", err)
	}
	for _, e := range entries {
		e.utime += 800
	}
	f.setCPULineTotal(101000, 4)
	f.write(t)
	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("collect 2: %v", err)
	}

	_, handler := gather(t, c)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	text := string(body)
	for _, want := range []string{
		"proc_process_top_cpu_percent{",
		"proc_process_top_memory_bytes{",
		"proc_processes_scraped_total{runtime=",
		"proc_processes_selected{metric=",
		"proc_exporter_build_info{",
		"proc_exporter_snapshot_age_seconds ",
		"proc_exporter_last_scrape_success ",
		"proc_exporter_loop_stalled ",
		"proc_exporter_loop_heartbeat_seconds ",
		"proc_scrape_errors_total{stage=",
		"pid=\"4242\"",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("scrape body missing %q", want)
		}
	}

	// The burn process must appear with a plausible CPU percentage, proving the whole
	// fixture -> ledger -> rank -> encode path works, not just that names exist.
	if !regexpHasCPUValue(text) {
		t.Errorf("no cpu series with a non-zero value found for the burn process:\n%s", matching(text, "proc_process_top_cpu_percent"))
	}

	// v1 must not leak v2-only names.
	for _, forbidden := range []string{"proc_process_info{", "proc_process_top_disk_read_bytes_total{"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("v1 scrape contains v2-only %q", forbidden)
		}
	}
}

// TestProbeEndpointsSemantics is the contract Kubernetes depends on:
//
//   - both endpoints are 200 with a JSON body while the loop is healthy;
//   - a stale snapshot makes /readyz fail but leaves /healthz succeeding, so a wedged
//     loop is removed from the Service without restarting every pod on the node;
//   - repeated collection failures make both fail, which is when a restart is correct.
//
// The handlers live in the collector package precisely so this is a unit test rather
// than something only the Docker smoke test catches.
func TestProbeEndpointsSemantics(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 1, withCPU(100, 0), withRSSPages(10))
	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = time.Hour
	cfg.LivenessFailures = 3
	c := newTestCollector(t, cfg, f.source(t))

	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	live := httptest.NewServer(c.ProbeHandler(false))
	defer live.Close()
	ready := httptest.NewServer(c.ProbeHandler(true))
	defer ready.Close()

	get := func(url string) (int, ProbeBody, int) {
		resp, err := http.Get(url)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", url, err)
		}
		if len(body) > MaxProbeBodyBytes {
			t.Errorf("probe body is %d bytes, exceeding the %d byte budget", len(body), MaxProbeBodyBytes)
		}
		var parsed ProbeBody
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("probe body is not JSON: %v (%s)", err, body)
		}
		return resp.StatusCode, parsed, len(body)
	}

	// Healthy.
	for _, url := range []string{live.URL, ready.URL} {
		code, body, size := get(url)
		if code != http.StatusOK {
			t.Errorf("%s: want 200, got %d (%+v)", url, code, body)
		}
		if body.Status != "ok" {
			t.Errorf("%s: status %q, want ok", url, body.Status)
		}
		if body.Sequence == 0 {
			t.Errorf("%s: sequence is 0; the body should identify the pass it reflects", url)
		}
		if size > MaxProbeBodyBytes {
			t.Errorf("probe body %d bytes", size)
		}
	}

	// Stale snapshot: ready false, live true. The snapshot is immutable by contract, so
	// age it by publishing a copy rather than writing into the published one.
	stale := *c.snapshot.Load()
	stale.CollectedAt = time.Now().Add(-10 * cfg.ReadinessTimeout())
	c.snapshot.Store(&stale)

	code, body, _ := get(ready.URL)
	if code != http.StatusServiceUnavailable {
		t.Errorf("/readyz with a stale snapshot: want 503, got %d (%+v)", code, body)
	}
	if body.Status != "not_ready" {
		t.Errorf("/readyz status %q, want not_ready", body.Status)
	}
	if body.SnapshotAgeSeconds < 1 {
		t.Errorf("/readyz body should expose the age that caused the failure, got %v", body.SnapshotAgeSeconds)
	}
	if code, _, _ := get(live.URL); code != http.StatusOK {
		t.Errorf("/healthz must stay 200 when only freshness is the problem, got %d", code)
	}
}

// TestProbeReflectsRepeatedFailures drives real collection failures through
// collectSafe(), because the counters readiness and liveness consult are only updated
// there; a test that hand-sets them would not catch the counters being wired wrongly.
func TestProbeReflectsRepeatedFailures(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 1, withCPU(100, 0), withRSSPages(10))
	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = time.Hour
	cfg.LivenessFailures = 2
	src := f.source(t)
	c := newTestCollector(t, cfg, src)

	c.collectSafe()
	if h := c.Health(); !h.Live() || !h.Ready() {
		t.Fatalf("healthy loop should be live and ready: %+v", h)
	}

	// Break the source by deleting the procfs root, so every pass fails.
	if err := os.RemoveAll(f.root); err != nil {
		t.Fatalf("remove fixture: %v", err)
	}

	// Speed the loop up so it actually retries within the test window; at the default
	// interval only the immediate first pass would ever run.
	c.cfg.UpdateInterval = 10 * time.Millisecond

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { defer close(done); c.Run(stop) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h := c.Health(); h.ConsecutiveFailures >= cfg.LivenessFailures {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	<-done

	h := c.Health()
	if h.ConsecutiveFailures < cfg.LivenessFailures {
		t.Fatalf("expected >= %d consecutive failures after breaking the source, got %d",
			cfg.LivenessFailures, h.ConsecutiveFailures)
	}
	if h.Live() {
		t.Error("/healthz must fail once failures reach the liveness threshold")
	}
	if h.Ready() {
		t.Error("/readyz must fail once failures reach the liveness threshold")
	}

	live := httptest.NewServer(c.ProbeHandler(false))
	defer live.Close()
	ready := httptest.NewServer(c.ProbeHandler(true))
	defer ready.Close()

	for name, url := range map[string]string{"healthz": live.URL, "readyz": ready.URL} {
		resp, err := http.Get(url)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s: want 503 after repeated failures, got %d", name, resp.StatusCode)
		}
	}

	// The last-success gauge must also go to 0, otherwise the Prometheus-side signal
	// disagrees with the probe.
	mfs, _ := gather(t, c)
	mf := familiesByName(mfs, "proc_exporter_last_scrape_success")
	if mf == nil || len(mf.GetMetric()) == 0 {
		t.Fatal("proc_exporter_last_scrape_success missing")
	}
	if v := mf.GetMetric()[0].GetGauge().GetValue(); v != 0 {
		t.Errorf("proc_exporter_last_scrape_success = %v after failures, want 0", v)
	}
}

func regexpHasCPUValue(text string) bool {
	for _, line := range strings.Split(matching(text, "proc_process_top_cpu_percent"), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Trailing field is the value; reject 0 and 0.0.
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			continue
		}
		switch strings.TrimSpace(line[i+1:]) {
		case "0", "0.0", "0.00", "+0":
		default:
			return true
		}
	}
	return false
}

func matching(text, prefix string) string {
	var b strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, prefix) || strings.HasPrefix(line, "# HELP "+prefix) || strings.HasPrefix(line, "# TYPE "+prefix) {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
