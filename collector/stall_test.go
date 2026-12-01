package collector

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// These tests cover the failure mode that counting failures cannot see: a collection pass
// that never returns. A read on a hung NFS or FUSE mount blocks in the kernel, so
// collect() never returns, collectSafe() never records anything, and Run's single-threaded
// ticker never fires again. Before the loop heartbeat was added, such a process served
// frozen metrics behind a permanently-green /healthz and was never restarted.
//
// Both directions are pinned: wedged must go not-live, merely-slow must not, because a
// false positive here restarts the exporter fleet-wide on large nodes.

// stallFixture builds a collector whose loop wedges on its first pass.
//
// The returned stop function must always be deferred. Releasing the blocked read is the
// only way Run can return (a blocked pass never reaches the select on `stop`), and a test
// that failed without doing so would leak a goroutine holding a temp dir. With it deferred,
// a regression makes the polling loops time out and the test go red in ~5s rather than
// hanging until CI's 10-minute limit.
func stallFixture(t *testing.T, stallFor time.Duration) (*ProcCollector, *blockingSource, func()) {
	t.Helper()

	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 1, withCPU(100, 0), withRSSPages(10))

	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = 20 * time.Millisecond
	cfg.LivenessFailures = 3
	// Comfortably longer than two intervals so a merely slow loop is not mistaken for a
	// wedged one, but short enough to keep the test quick.
	cfg.LivenessStallTimeout = stallFor

	blocking := newBlockingSource(f.source(t))
	c := newTestCollector(t, cfg, blocking)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(stop)
	}()

	var stopped bool
	stopFn := func() {
		if stopped {
			return
		}
		stopped = true
		close(stop)
		blocking.release()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("collection loop did not exit after being released")
		}
	}
	return c, blocking, stopFn
}

// TestWedgedLoopBecomesUnlive is the regression test for the wedged-exporter defect: a
// pass that blocks forever must eventually fail liveness even though it never reports a
// failure.
func TestWedgedLoopBecomesUnlive(t *testing.T) {
	c, blocking, stop := stallFixture(t, 300*time.Millisecond)
	defer stop()

	if !blocking.waitForEntry(2 * time.Second) {
		t.Fatal("collection loop never reached AllProcs")
	}

	// While blocked, nothing in the loop itself can run, so an external health check is
	// the only way to notice.
	var h Health
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h = c.Health(); h.LoopStalled {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !h.LoopStalled {
		t.Fatalf("a pass blocked for more than %s must be reported as stalled: %+v", c.cfg.StallTimeout(), h)
	}
	// The distinguishing property: this pass has not failed, it has not finished. The
	// failure counter alone can never see it.
	if h.ConsecutiveFailures != 0 {
		t.Errorf("a blocked pass must not count as a failure: %+v", h)
	}
	if h.Live() {
		t.Error("/healthz must fail while the loop is wedged, otherwise the pod is never restarted")
	}
	if h.Ready() {
		t.Error("/readyz must fail while the loop is wedged")
	}

	// Through the real handlers, since that is what kubelet polls.
	live := httptest.NewServer(c.ProbeHandler(false))
	defer live.Close()
	ready := httptest.NewServer(c.ProbeHandler(true))
	defer ready.Close()
	for name, url := range map[string]string{"healthz": live.URL, "readyz": ready.URL} {
		resp, err := http.Get(url)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s while wedged: want 503, got %d (%s)", name, resp.StatusCode, body)
		}
		// Liveness must say *why*. Without this an operator reads "503" and goes looking
		// at /proc permissions instead of at a hung mount.
		if name == "healthz" && !strings.Contains(string(body), `"loop_stalled":true`) {
			t.Errorf("%s body should report loop_stalled: %s", name, body)
		}
	}

	// And scrapeable, for fleet-scale alerting.
	mfs, _ := gather(t, c)
	mf := familiesByName(mfs, "proc_exporter_loop_stalled")
	if mf == nil {
		t.Fatal("proc_exporter_loop_stalled must be exported")
	}
	if v := mf.GetMetric()[0].GetGauge().GetValue(); v != 1 {
		t.Errorf("proc_exporter_loop_stalled = %v while wedged, want 1", v)
	}

	// Recovery: an exporter whose mount comes back must heal itself rather than stay
	// marked dead until the next restart.
	recovered := false
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		blocking.release()
		if h := c.Health(); h.Live() && !h.LoopStalled {
			recovered = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !recovered {
		t.Fatalf("the loop must return to live after the read unblocks: %+v", c.Health())
	}

	stop()

	mfsAfter, _ := gather(t, c)
	if mf := familiesByName(mfsAfter, "proc_exporter_loop_stalled"); mf != nil {
		if v := mf.GetMetric()[0].GetGauge().GetValue(); v != 0 {
			t.Errorf("proc_exporter_loop_stalled = %v after recovery, want 0", v)
		}
	}
}

// TestSlowButProgressingLoopStaysLive guards the other direction: the stall check must not
// restart an exporter that is merely slow, which on a node with tens of thousands of
// processes would crash-loop the whole DaemonSet.
func TestSlowButProgressingLoopStaysLive(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 1, withCPU(100, 0), withRSSPages(10))

	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = 10 * time.Millisecond
	// The window is only ~5 passes wide and each pass takes 4x the tick, so a heartbeat
	// stamped at completion rather than at start would trip here.
	cfg.LivenessStallTimeout = 200 * time.Millisecond

	slow := &slowSource{inner: f.source(t), delay: 40 * time.Millisecond}
	c := newTestCollector(t, cfg, slow)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(stop)
	}()

	time.Sleep(700 * time.Millisecond) // ~3.5x the stall window
	h := c.Health()
	close(stop)
	<-done

	if h.LoopStalled || !h.Live() {
		t.Errorf("a loop that keeps starting passes must stay live despite being slow: %+v", h)
	}
	if h.LoopStallAge > cfg.StallTimeout() {
		t.Errorf("heartbeat age %v exceeded the %s window although passes were completing", h.LoopStallAge, cfg.StallTimeout())
	}
}

// TestStallTimeoutDerivedAndConfigurable pins the default so it cannot be tightened
// accidentally: a stall window close to the readiness window would restart pods for
// ordinary slowness.
func TestStallTimeoutDerivedAndConfigurable(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.UpdateInterval = 5 * time.Second

	if got, want := cfg.StallTimeout(), 10*5*time.Second; got != want {
		t.Errorf("derived stall timeout = %v, want %v (10 intervals, ~3x the readiness window)", got, want)
	}
	if cfg.StallTimeout() <= cfg.ReadinessTimeout() {
		t.Errorf("stall timeout %v must exceed readiness timeout %v so an exporter is pulled from the Service before it is restarted",
			cfg.StallTimeout(), cfg.ReadinessTimeout())
	}

	cfg.LivenessStallTimeout = 90 * time.Second
	if got := cfg.StallTimeout(); got != 90*time.Second {
		t.Errorf("explicit stall timeout ignored: got %v", got)
	}
}
