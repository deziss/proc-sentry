package collector

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
)

// gather runs a full registry Gather and returns "name{labels} value" lines.
func gather(t testing.TB, c *ProcCollector) ([]*dto.MetricFamily, http.Handler) {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("register: %v", err)
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	return mfs, promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
}

func familiesByName(mfs []*dto.MetricFamily, name string) *dto.MetricFamily {
	for _, mf := range mfs {
		if mf.GetName() == name {
			return mf
		}
	}
	return nil
}

func requireMetric(t testing.TB, mfs []*dto.MetricFamily, name string) *dto.MetricFamily {
	t.Helper()
	mf := familiesByName(mfs, name)
	if mf == nil {
		var names []string
		for _, m := range mfs {
			names = append(names, m.GetName())
		}
		t.Fatalf("metric %s missing; have %v", name, names)
	}
	return mf
}

// TestCollectIsConcurrencySafe is the regression test for the data race that motivated
// this hardening pass: Collect() used to resolve ports by writing Process.Ports onto
// structs still owned by the collection loop, and client_golang runs Collect in its own
// goroutine per scrape. Run it with -race.
//
// It is the verification for the "no data race under concurrent scrapes" success
// criterion, and it only fails meaningfully on Linux (the race detector is unavailable on
// the Windows dev host).
func TestCollectIsConcurrencySafe(t *testing.T) {
	f := newProcFixture(t)
	for pid := 100; pid < 130; pid++ {
		f.add(t, pid, withCPU(uint64(pid), 1), withRSSPages(uint64(pid*10)), withDisk(uint64(pid), uint64(pid)))
	}

	cfg := testConfig(f.write(t))
	cfg.EnablePorts = true // the write that used to race
	src := f.source(t)
	c := newTestCollector(t, cfg, src)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.Run(stop)
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	var scrapes sync.WaitGroup
	for s := 0; s < 8; s++ {
		scrapes.Add(1)
		go func() {
			defer scrapes.Done()
			reg := prometheus.NewRegistry()
			if err := reg.Register(c); err != nil {
				t.Errorf("register: %v", err)
				return
			}
			for i := 0; i < 200; i++ {
				if _, err := reg.Gather(); err != nil {
					t.Errorf("gather: %v", err)
					return
				}
			}
		}()
	}
	scrapes.Wait()
}

// TestCollectDoesNotReadProcFromScrapePath pins the rule that made scrape cost
// independent of host load: every /proc read belongs on the collection schedule.
func TestCollectDoesNotReadProcFromScrapePath(t *testing.T) {
	f := newProcFixture(t)
	for pid := 200; pid < 220; pid++ {
		f.add(t, pid, withCPU(uint64(pid), 1), withRSSPages(uint64(pid)))
	}
	cfg := testConfig(f.write(t))
	cfg.EnablePorts = true

	src := f.source(t)
	c := newTestCollector(t, cfg, src)
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	counting := &countingSource{inner: src}
	c.src = counting

	reg := prometheus.NewRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("register: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := reg.Gather(); err != nil {
			t.Fatalf("gather: %v", err)
		}
	}
	if counting.reads != 0 {
		t.Errorf("Collect() must not enumerate /proc; it performed %d AllProcs reads", counting.reads)
	}
}

// TestCollectInvalidUTF8CommandSurvives feeds the exporter a process whose name contains
// bytes that are not valid UTF-8 — anything a local user can do by naming their own
// process that way. Metric construction used to panic on it, and nothing in the pinned
// client_golang or promhttp recovers a collector panic, so the whole exporter died on
// every scrape.
func TestCollectInvalidUTF8CommandSurvives(t *testing.T) {
	f := newProcFixture(t)
	f.add(t, 555, withComm("bad\xff\xfenname"), withCPU(5, 5), withRSSPages(50))
	cfg := testConfig(f.write(t))

	c := newTestCollector(t, cfg, f.source(t))
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	_, handler := gather(t, c)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape must succeed; got HTTP %d", rec.Code)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "proc_process_top_memory_bytes") {
		t.Fatal("expected the process to still be exported")
	}
	if strings.Contains(body, "bad\xff\xfenname") {
		t.Error("raw invalid UTF-8 reached the exposition format")
	}

	// Sanitisation handled it, so the panic counter must stay clean — otherwise a real
	// panic would be indistinguishable from ordinary noise.
	mfs, _ := gather(t, c)
	if mf := familiesByName(mfs, "proc_scrape_panics_total"); mf != nil {
		for _, m := range mf.GetMetric() {
			if m.GetCounter().GetValue() != 0 {
				t.Errorf("panics must be 0 when sanitisation handled the bad name; got %v",
					m.GetCounter().GetValue())
			}
		}
	}
}

// TestCollectSurvivesPanicInEmission exercises the recovery backstop directly: even if a
// future change reintroduces a panic inside metric emission, one scrape must degrade and
// the process must live.
func TestCollectSurvivesPanicInEmission(t *testing.T) {
	f := newProcFixture(t)
	f.add(t, 600, withCPU(1, 1), withRSSPages(10))
	cfg := testConfig(f.write(t))
	c := newTestCollector(t, cfg, f.source(t))
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	// A descriptor whose label count is wrong makes NewConstMetric fail; calling the
	// Must* variant would panic. c.send must count it instead.
	bad := prometheus.NewDesc("proc_test_bad", "help", []string{"one"}, nil)
	ch := make(chan prometheus.Metric, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.send(ch, bad, prometheus.GaugeValue, 1, "a", "b") // 2 values for 1 label
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("send did not return")
	}

	mfs, _ := gather(t, c)
	mf := requireMetric(t, mfs, "proc_scrape_errors_total")
	var total float64
	for _, m := range mf.GetMetric() {
		total += m.GetCounter().GetValue()
	}
	if total == 0 {
		t.Error("a rejected metric build must be counted, not silently dropped")
	}
}

// TestCPUPIDReuseNoInheritance is the end-to-end version of the PID-reuse fix: two
// collect() passes where PID 123 is replaced by an unrelated process that happens to get
// the same PID.
func TestCPUPIDReuseNoInheritance(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	// A long-lived process at PID 123 that has accumulated a lot of CPU.
	f.add(t, 123, withStarttime(5000), withCPU(500000, 0), withRSSPages(10))
	f.add(t, 124, withStarttime(6000), withCPU(100, 0), withRSSPages(10))

	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = time.Hour // drive collect() manually
	c := newTestCollector(t, cfg, f.source(t))

	if err := c.collect(); err != nil {
		t.Fatalf("first collect: %v", err)
	}

	// PID 123 exits and is immediately recycled by an unrelated process that has barely
	// run. Same PID, different start time, cumulative ticks back near zero.
	f.remove(123)
	f.setCPULineTotal(101000, 4)
	f.add(t, 123, withStarttime(999999), withCPU(1, 0), withRSSPages(10), withComm("recycled"))
	f.write(t)

	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("second collect: %v", err)
	}

	snap := c.snapshot.Load()
	if snap == nil {
		t.Fatal("no snapshot published")
	}
	if snap.DeltaState != DeltaOK {
		t.Fatalf("system time advanced, so deltas should be computable; got %v", snap.DeltaState)
	}

	var recycled *Process
	for _, p := range snap.Samples {
		if p.PID == 123 {
			recycled = p
		}
	}
	if recycled == nil {
		t.Fatal("recycled PID 123 missing from the snapshot")
	}

	// Correct behaviour: a brand-new identity has no previous sample, so no CPU value is
	// reported. Inheriting the ledger entry under a PID-only key instead produces a huge
	// (or nonsense) percentage.
	if recycled.CPUValid {
		t.Fatalf("recycled PID reported CPU %v%%; a new identity must have no delta", recycled.CPUPct)
	}
}

// TestCPURecomputesAfterPIDReuse makes sure the fix does not merely suppress CPU forever:
// the pass after the reuse must report the successor's real usage. Keying the ledger by PID
// only would leave the new identity poisoned for as long as its cumulative ticks stayed
// below the dead process's.
func TestCPURecomputesAfterPIDReuse(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 123, withStarttime(5000), withCPU(400000, 0), withRSSPages(10))
	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = time.Hour
	c := newTestCollector(t, cfg, f.source(t))
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	// Reuse: same PID, new start time, cumulative ticks back near zero.
	f.remove(123)
	f.setCPULineTotal(101000, 4)
	succ := f.add(t, 123, withStarttime(888000), withCPU(1000, 0), withRSSPages(10), withComm("successor"))
	f.write(t)
	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("collect (reuse pass): %v", err)
	}

	snap := c.snapshot.Load()
	for _, p := range snap.Samples {
		if p.PID == 123 && p.CPUValid {
			t.Fatalf("successor reported CPU %v%% on the reuse pass; it has no previous sample", p.CPUPct)
		}
	}

	// Next interval: the successor must now report its real usage, 100 ticks over 1000
	// core-seconds on 4 cores => 1/10*100*4 = 40%.
	succ.utime = 1100
	f.setCPULineTotal(102000, 4)
	f.write(t)
	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("collect (post-reuse pass): %v", err)
	}

	snap = c.snapshot.Load()
	var p *Process
	for _, s := range snap.Samples {
		if s.PID == 123 {
			p = s
		}
	}
	if p == nil {
		t.Fatal("successor missing")
	}
	if !p.CPUValid {
		t.Fatal("successor CPU must be computable one interval after the reuse")
	}
	if diff := math.Abs(p.CPUPct - 40); diff > 0.001 {
		t.Errorf("successor CPUPct: want 40, got %v", p.CPUPct)
	}
}

// TestCPUNotInheritedAcrossRebootLikeJump guards the other direction: a PID whose start
// time is unchanged must keep computing normally (i.e. the fix does not disable CPU).
func TestCPUNotInheritedAcrossRebootLikeJump(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 300, withStarttime(5000), withCPU(1000, 0), withRSSPages(10))
	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = time.Hour
	c := newTestCollector(t, cfg, f.source(t))
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	// 1000 ticks of system time advance (ticks/100 => 10s), process burns 500 ticks (5s)
	// on 4 cores => 5/10*100*4 = 200%.
	f.setCPULineTotal(101000, 4)
	f.procs[0].utime = 1500
	f.write(t)
	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	snap := c.snapshot.Load()
	var p *Process
	for _, s := range snap.Samples {
		if s.PID == 300 {
			p = s
		}
	}
	if p == nil {
		t.Fatal("pid 300 missing")
	}
	if !p.CPUValid {
		t.Fatal("CPU should be computable for a stable identity")
	}
	if diff := math.Abs(p.CPUPct - 200); diff > 0.001 {
		t.Errorf("CPUPct: want 200, got %v", p.CPUPct)
	}
}

// TestFirstPassEmitsNoCPU covers the "a delta needs two samples" rule: the first pass
// must not fabricate zeros that look like an idle host.
func TestFirstPassEmitsNoCPU(t *testing.T) {
	f := newProcFixture(t)
	f.add(t, 700, withCPU(100, 10), withRSSPages(10))
	cfg := testConfig(f.write(t))
	c := newTestCollector(t, cfg, f.source(t))

	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}
	snap := c.snapshot.Load()
	if snap.DeltaState != DeltaFirstPass {
		t.Errorf("DeltaState: want first_pass, got %v", snap.DeltaState)
	}
	for _, p := range snap.Samples {
		if p.CPUValid {
			t.Errorf("pid %d: CPU must not be valid on the first pass", p.PID)
		}
	}

	mfs, _ := gather(t, c)
	mf := requireMetric(t, mfs, "proc_exporter_cpu_delta_state")
	for _, m := range mf.GetMetric() {
		state := ""
		for _, l := range m.GetLabel() {
			if l.GetName() == "state" {
				state = l.GetValue()
			}
		}
		if state == "ok" && m.GetGauge().GetValue() == 1 {
			t.Error("delta state must not be 'ok' on the first pass")
		}
	}
}

// TestNonAdvancingSystemTimeWithholdsCPU covers the fabricated-denominator fix: a
// non-positive system delta used to be replaced by 1, which turned an uncomputable sample
// into an enormous plausible-looking percentage.
func TestNonAdvancingSystemTimeWithholdsCPU(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 800, withCPU(5000, 0), withRSSPages(10))
	cfg := testConfig(f.write(t))
	c := newTestCollector(t, cfg, f.source(t))

	// First pass establishes the baseline.
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	// System time does not advance (clock step / suspend-resume), but the process's
	// cumulative CPU jumped.
	f.procs[0].utime = 500000
	f.write(t)
	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	snap := c.snapshot.Load()
	if snap.DeltaState != DeltaUnavailable {
		t.Errorf("DeltaState: want unavailable, got %v", snap.DeltaState)
	}
	for _, p := range snap.Samples {
		if p.CPUValid {
			t.Errorf("pid %d: CPU must be withheld when the system delta is unusable", p.PID)
		}
		if p.CPUPct > 1000 {
			t.Errorf("pid %d: implausible CPU %v%% (fabricated denominator?)", p.PID, p.CPUPct)
		}
	}

	mfs, _ := gather(t, c)
	// No CPU series may be exported for a withheld interval.
	if mf := familiesByName(mfs, "proc_process_top_cpu_percent"); mf != nil && len(mf.GetMetric()) != 0 {
		t.Errorf("expected no CPU series while deltas are unavailable, got %d", len(mf.GetMetric()))
	}
}

// TestReadinessReflectsFreshness drives the health state machine that the probe handlers
// expose: not ready before a snapshot, ready after one, and not ready again once it goes
// stale, while liveness survives a merely stale snapshot.
func TestReadinessReflectsFreshness(t *testing.T) {
	f := newProcFixture(t)
	f.add(t, 900, withCPU(1, 1), withRSSPages(10))
	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = 20 * time.Millisecond
	cfg.LivenessFailures = 3
	c := newTestCollector(t, cfg, f.source(t))

	if h := c.Health(); h.Ready() {
		t.Error("must not be ready before the first snapshot")
	}
	if !c.Health().Live() {
		t.Error("must be live before the first snapshot (no failures yet)")
	}

	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}
	h := c.Health()
	if !h.HasSnapshot || !h.Ready() {
		t.Fatalf("must be ready right after a successful pass: %+v", h)
	}

	// Age the snapshot beyond the readiness window without touching liveness counters.
	snap := c.snapshot.Load()
	snap.CollectedAt = time.Now().Add(-10 * cfg.UpdateInterval)
	h = c.Health()
	if h.Ready() {
		t.Error("must not be ready once the snapshot is stale")
	}
	if !h.Live() {
		t.Error("a stale snapshot alone must not request a restart")
	}

	// Repeated failures do request a restart.
	for i := 0; i < cfg.LivenessFailures; i++ {
		c.recordFailure()
	}
	if c.Health().Live() {
		t.Error("crossing the failure threshold must make the process unlive")
	}
	if c.Health().Ready() {
		t.Error("crossing the failure threshold must also make the process unready")
	}

	c.recordSuccess()
	if !c.Health().Live() {
		t.Error("a success must reset the failure counter")
	}
}

// TestPortResolutionBudgetOmitsAttributes covers the bounded-expensive-work rule: when the
// deadline has passed, ports are omitted instead of stalling the collection loop.
func TestPortResolutionBudgetOmitsAttributes(t *testing.T) {
	f := newProcFixture(t)
	f.add(t, 950, withCPU(1, 1), withRSSPages(10), withListener(1, 8080))
	cfg := testConfig(f.write(t))
	cfg.EnablePorts = true
	c := newTestCollector(t, cfg, f.source(t))
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}
	snap := c.snapshot.Load()
	if len(snap.Union) == 0 {
		t.Fatal("fixture process should be selected")
	}

	// Expired deadline: the loop must stop attributing ports rather than keep working.
	for _, p := range snap.Union {
		p.Ports = ""
	}
	before := portResolveCount(t, c)
	c.resolveAttributes(snap.Union, time.Now().Add(-time.Second))
	for _, p := range snap.Union {
		// "Omitted" must not look like "has no listeners": in schema v1 ports is a
		// label, so conflating them re-identifies the series.
		if p.Ports != portsOmitted {
			t.Errorf("pid %d: ports should be %q once the budget is exhausted, got %q", p.PID, portsOmitted, p.Ports)
		}
	}
	if !c.portsTruncat.Load() {
		t.Error("budget exhaustion must be recorded")
	}
	// Issue 2: the counter must report the number of processes dropped, not just the
	// fact that a transition happened.
	if after := portResolveCount(t, c); after-before != float64(len(snap.Union)) {
		t.Errorf("port_resolve counter rose by %v, want %d (one per skipped process)",
			after-before, len(snap.Union))
	}
}

// TestPortResolveCounterFiresEveryOverBudgetPass is the regression test for the
// edge-triggered counter: the documented alert
// rate(proc_scrape_errors_total{stage="port_resolve"}[5m]) > 0 must fire on an exporter
// that stays over budget, which an Inc-on-transition-only could never do.
func TestPortResolveCounterFiresEveryOverBudgetPass(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 951, withCPU(1, 1), withRSSPages(10), withListener(1, 8080))
	cfg := testConfig(f.write(t))
	cfg.EnablePorts = true
	c := newTestCollector(t, cfg, f.source(t))
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	expired := time.Now().Add(-time.Second)
	first := portResolveCount(t, c)
	for pass := 1; pass <= 3; pass++ {
		c.resolveAttributes(c.snapshot.Load().Union, expired)
		got := portResolveCount(t, c)
		if want := first + float64(pass); got != want {
			t.Fatalf("after %d over-budget passes: counter is %v, want %v (it must grow every pass)", pass, got, want)
		}
	}

	// A recovery must not add to the *error* counter.
	c.resolveAttributes(c.snapshot.Load().Union, time.Now().Add(time.Minute))
	if got := portResolveCount(t, c); got != first+3 {
		t.Errorf("recovery must not increment the error counter: got %v, want %v", got, first+3)
	}
	if c.portsTruncat.Load() {
		t.Error("recovery must clear the truncation flag")
	}
}

// portResolveCount reads proc_scrape_errors_total{stage="port_resolve"}.
func portResolveCount(t testing.TB, c *ProcCollector) float64 {
	t.Helper()
	mfs, _ := gather(t, c)
	mf := familiesByName(mfs, "proc_scrape_errors_total")
	if mf == nil {
		t.Fatal("proc_scrape_errors_total missing")
	}
	for _, m := range mf.GetMetric() {
		for _, lp := range m.GetLabel() {
			if lp.GetName() == "stage" && lp.GetValue() == "port_resolve" {
				return m.GetCounter().GetValue()
			}
		}
	}
	t.Fatal(`no proc_scrape_errors_total{stage="port_resolve"} series`)
	return 0
}

// TestEveryErrorStageIsEmitted keeps errorStages honest: a stage that is incremented but
// not listed disappears from /metrics until it fires, which is enough to break an
// absent()-based alert on a healthy exporter.
func TestEveryErrorStageIsEmitted(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 952, withCPU(1, 1), withRSSPages(10))
	c := newTestCollector(t, testConfig(f.write(t)), f.source(t))

	mfs, _ := gather(t, c)
	seen := map[string]bool{}
	for _, m := range familiesByName(mfs, "proc_scrape_errors_total").GetMetric() {
		for _, lp := range m.GetLabel() {
			if lp.GetName() == "stage" {
				seen[lp.GetValue()] = true
			}
		}
	}
	for _, stage := range errorStages {
		if !seen[stage] {
			t.Errorf("stage %q is not emitted; add it to errorStages so it is pre-seeded", stage)
		}
	}

	// And the reverse, which is the more dangerous direction: a stage that is
	// incremented somewhere but absent from errorStages emits no series until its first
	// error, so absent()-based alerts fire on healthy exporters. Extract the stage names
	// from the source rather than restating a list, so renaming or adding one in code is
	// caught here.
	src := readPackageSource(t)
	for _, stage := range stageNamesInSource(t, src) {
		found := false
		for _, want := range errorStages {
			if want == stage {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("stage %q is incremented in code but missing from errorStages, so it is not pre-seeded", stage)
		}
	}
}

// stageNamesInSource returns every literal stage passed to errorCount.WithLabelValues.
func stageNamesInSource(t testing.TB, src string) []string {
	t.Helper()
	const marker = `errorCount.WithLabelValues("`
	var out []string
	for i := 0; ; {
		j := strings.Index(src[i:], marker)
		if j < 0 {
			break
		}
		j += i + len(marker)
		k := strings.Index(src[j:], `"`)
		if k < 0 {
			t.Fatal("unterminated string literal after errorCount.WithLabelValues(")
		}
		name := src[j : j+k]
		if name != "stage" && !containsString(out, name) {
			out = append(out, name)
		}
		i = j + k
	}
	if len(out) == 0 {
		t.Fatal("found no error stages in the collector source; the extraction is stale")
	}
	return out
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// readPackageSource concatenates the non-test Go files of this package so a test can
// assert a textual invariant across the implementation.
func readPackageSource(t testing.TB) string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	var b strings.Builder
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		b.Write(data)
	}
	return b.String()
}

// TestSelectTopNDeterministic pins tie-breaking: with equal values, ranking must not depend
// on the order /proc happened to list processes in, otherwise rank churns every scrape.
func TestSelectTopNDeterministic(t *testing.T) {
	build := func() []*Process {
		ps := make([]*Process, 0, 10)
		for i := 1; i <= 10; i++ {
			// Identical values everywhere: a pure tie.
			ps = append(ps, &Process{
				PID:    i,
				Key:    ProcessKey{PID: uint64(i), Starttime: uint64(i)},
				MemRSS: 100,
			})
		}
		return ps
	}

	var first []int
	for iter := 0; iter < 50; iter++ {
		lists, _, _ := rankDimensions(build(), 3)
		var got []int
		for _, p := range lists[DimIndexMemory] {
			got = append(got, p.PID)
		}
		if first == nil {
			first = got
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(first) {
			t.Fatalf("iteration %d: ranking changed: %v vs %v", iter, got, first)
		}
	}
}

// TestResolveAttributesUsesRealFixture covers the executable fallback: without SYS_PTRACE
// (and on any non-Linux host) Executable() fails, and the path label falls back to comm so
// it is never empty.
func TestResolveAttributesUsesRealFixture(t *testing.T) {
	f := newProcFixture(t)
	f.add(t, 960, withComm("fallback-me"), withCPU(1, 1), withRSSPages(10))
	cfg := testConfig(f.write(t))
	cfg.EnablePorts = false
	c := newTestCollector(t, cfg, f.source(t))
	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	snap := c.snapshot.Load()
	found := false
	for _, p := range snap.Union {
		if p.PID != 960 {
			continue
		}
		found = true
		if p.FullPath == "" {
			t.Error("full_path must never be empty")
		}
	}
	if !found {
		t.Skip("fixture process not selected")
	}
}
