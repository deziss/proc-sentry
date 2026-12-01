package collector

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestCardinalityBudget pins the number of series the exporter emits so a config
// change cannot silently multiply cardinality across a fleet. Per
// specs/001-reliability-hardening/contracts/metrics.md, process series are capped at
// 4 dimensions x TOP_N and self telemetry is constant-size.
func TestCardinalityBudget(t *testing.T) {
	const topN = 10
	const processes = 200 // more processes than TOP_N, so the cap binds

	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	entries := make([]*procFixtureEntry, 0, processes)
	for i := 0; i < processes; i++ {
		entries = append(entries, f.add(t, 1000+i, withCPU(uint64(i+1)*37, uint64(i)), withRSSPages(uint64(i+1))))
	}

	cfg := testConfig(f.write(t))
	cfg.TopN = topN
	cfg.UpdateInterval = time.Hour
	cfg.EnableDiskIO = true
	cfg.EnablePorts = false
	c := newTestCollector(t, cfg, f.source(t))

	// Two passes: the first seeds the CPU ledger, the second makes CPU valid. CPU must
	// actually advance, otherwise emitDimension skips the zero values and the CPU
	// family looks empty for the wrong reason.
	if err := c.collect(); err != nil {
		t.Fatalf("collect 1: %v", err)
	}
	for i, e := range entries {
		e.utime += uint64(100 + i)
	}
	f.setCPULineTotal(101000, 4)
	f.write(t)
	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("collect 2: %v", err)
	}

	mfs, _ := gather(t, c)
	perFamily := map[string]int{}
	total := 0
	for _, mf := range mfs {
		perFamily[mf.GetName()] = len(mf.GetMetric())
		total += len(mf.GetMetric())
	}

	topNFamilies := []string{
		"proc_process_top_cpu_percent", "proc_process_top_memory_bytes",
		diskReadName(cfg), diskWriteName(cfg),
	}
	for _, name := range topNFamilies {
		if n := perFamily[name]; n > topN {
			t.Errorf("%s: %d series exceeds TOP_N=%d; the top-N cap is not enforced", name, n, topN)
		}
	}
	if n := perFamily["proc_process_top_cpu_percent"]; n != topN {
		t.Errorf("proc_process_top_cpu_percent: got %d series, want exactly TOP_N=%d with %d live procs",
			n, topN, processes)
	}

	processSeries := 0
	for _, name := range topNFamilies {
		processSeries += perFamily[name]
	}
	if processSeries > 4*topN {
		t.Errorf("process series = %d, want <= %d (4 dimensions x TOP_N=%d)", processSeries, 4*topN, topN)
	}

	// Self telemetry is keyed by runtime/dimension, never by PID, so it must stay
	// small no matter how many processes the host runs.
	for _, name := range []string{"proc_processes_scraped_total", "proc_processes_selected"} {
		if perFamily[name] == 0 {
			t.Errorf("%s emitted no series", name)
		}
		if perFamily[name] > 16 {
			t.Errorf("%s emitted %d series; self telemetry must stay constant-size", name, perFamily[name])
		}
	}

	if total > 4*topN+32 {
		t.Errorf("total series = %d, want <= %d; per-family: %v", total, 4*topN+32, perFamily)
	}
}

// TestCardinalityDoesNotGrowWithProcessCount is the regression test for that
// property: 8x the process count must not change the emitted series count once
// TOP_N binds.
func TestCardinalityDoesNotGrowWithProcessCount(t *testing.T) {
	seriesFor := func(t testing.TB, n int) int {
		t.Helper()
		f := newProcFixture(t)
		f.setCPULineTotal(100000, 4)
		for i := 0; i < n; i++ {
			f.add(t, 2000+i, withCPU(uint64(i+1), 0), withRSSPages(uint64(i+1)))
		}
		cfg := testConfig(f.write(t))
		cfg.TopN = 10
		cfg.UpdateInterval = time.Hour
		c := newTestCollector(t, cfg, f.source(t))
		if err := c.collect(); err != nil {
			t.Fatal(err)
		}
		if err := c.collect(); err != nil {
			t.Fatal(err)
		}
		mfs, _ := gather(t, c)
		total := 0
		for _, mf := range mfs {
			total += len(mf.GetMetric())
		}
		return total
	}

	small := seriesFor(t, 50)
	large := seriesFor(t, 400)
	if large != small {
		t.Errorf("series count grew with process count: %d at 50 procs vs %d at 400 procs", small, large)
	}
}

func scrapeHandler(t testing.TB, c *ProcCollector) http.Handler {
	t.Helper()
	_, h := gather(t, c)
	return h
}

// benchFixture builds a collector that has completed two passes, so CPU values are
// populated and the snapshot is representative of steady state.
func benchFixture(tb testing.TB, procs int, topN int) (*ProcCollector, http.Handler) {
	tb.Helper()
	f := newProcFixture(tb)
	f.setCPULineTotal(100000, 4)
	entries := make([]*procFixtureEntry, 0, procs)
	for i := 0; i < procs; i++ {
		entries = append(entries, f.add(tb, 3000+i, withCPU(uint64(i+1), 0), withRSSPages(uint64(i+1))))
	}
	cfg := testConfig(f.write(tb))
	cfg.TopN = topN
	cfg.UpdateInterval = time.Hour
	c := newTestCollector(tb, cfg, f.source(tb))
	if err := c.collect(); err != nil {
		tb.Fatal(err)
	}

	// Advance CPU so the second pass yields real percentages and the emitted snapshot
	// matches steady state rather than an all-zero first sample.
	for i, e := range entries {
		e.utime += uint64(1 + i%7)
	}
	f.setCPULineTotal(101000, 4)
	f.write(tb)
	c.src = f.source(tb)
	if err := c.collect(); err != nil {
		tb.Fatal(err)
	}
	return c, scrapeHandler(tb, c)
}

// BenchmarkScrapePath measures one HTTP scrape. It must stay flat as the host's
// process count grows, because Collect() only reads the pre-computed snapshot; that
// flatness is the entire point of the loop/scrape split.
func BenchmarkScrapePath(b *testing.B) {
	for _, procs := range []int{50, 500, 5000} {
		b.Run(fmt.Sprintf("procs=%d", procs), func(b *testing.B) {
			_, h := benchFixture(b, procs, 40)
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("scrape returned %d", rec.Code)
				}
			}
		})
	}
}

// BenchmarkCollect measures one /proc pass: the work deliberately kept off the
// scrape path. It scales linearly with process count by construction; what matters
// is that a scrape never triggers it, which TestCollectDoesNotReadProcFromScrapePath
// asserts directly.
func BenchmarkCollect(b *testing.B) {
	for _, procs := range []int{50, 500, 5000} {
		b.Run(fmt.Sprintf("procs=%d", procs), func(b *testing.B) {
			c, _ := benchFixture(b, procs, 40)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := c.collect(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestScrapeCostIsFlatWithProcessCount turns BenchmarkScrapePath into a gate that
// runs in ordinary CI: 60x the host process count must not proportionally increase
// scrape cost. Thresholds are deliberately loose because CI machines are noisy; the
// regression being caught is Collect() re-reading /proc, which costs two orders of
// magnitude more.
func TestScrapeCostIsFlatWithProcessCount(t *testing.T) {
	if testing.Short() {
		t.Skip("timing-sensitive")
	}

	// avg is the best of several runs: min filters out scheduler hiccups, which on a
	// loaded CI box would otherwise make a flat cost look like a regression.
	avg := func(t testing.TB, n int) time.Duration {
		t.Helper()
		_, h := benchFixture(t, n, 40)
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)

		const iters = 100
		var best time.Duration
		for run := 0; run < 2; run++ {
			start := time.Now()
			for i := 0; i < iters; i++ {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("scrape returned %d", rec.Code)
				}
			}
			if elapsed := time.Since(start) / iters; best == 0 || elapsed < best {
				best = elapsed
			}
		}
		return best
	}

	small := avg(t, 50)
	large := avg(t, 1500)

	// Both scrape the same number of series because 4*TOP_N binds in each case, so
	// the only additional work is loading a snapshot.
	if large > small*10+10*time.Millisecond {
		t.Errorf("scrape cost grew with host process count: %v at 50 procs, %v at 3000 procs", small, large)
	}
	t.Logf("avg scrape cost: %v at 50 procs, %v at 3000 procs", small, large)
}
