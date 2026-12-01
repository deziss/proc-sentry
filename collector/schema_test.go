package collector

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/deziss/proc-sentry/config"
	dto "github.com/prometheus/client_model/go"
)

// v1Golden is the exact set of (metric family, label names) pairs that shipped at
// HEAD before the reliability rewrite. It is a compatibility contract, not a
// snapshot of convenience: the Grafana dashboard in this repo and every downstream
// alert rule group by these labels. If this test fails, the change is a breaking
// change for users and needs a major version bump plus a migration note in
// specs/001-reliability-hardening/contracts/metrics.md.
var v1Golden = map[string]string{
	"proc_process_top_cpu_percent":      "command,container_id,full_path,hostname,pid,ports,rank,runtime,user",
	"proc_process_top_memory_bytes":     "command,container_id,full_path,hostname,pid,ports,rank,runtime,user",
	"proc_process_top_disk_read_bytes":  "command,container_id,full_path,hostname,pid,ports,rank,runtime,user",
	"proc_process_top_disk_write_bytes": "command,container_id,full_path,hostname,pid,ports,rank,runtime,user",
}

// TestSchemaV1LabelSetsUnchanged is the non-breaking-metrics guarantee (FR-020).
func TestSchemaV1LabelSetsUnchanged(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	entries := []*procFixtureEntry{
		f.add(t, 100, withCPU(5000, 100), withRSSPages(1000), withComm("worker"), withUID(0), withDisk(4096, 2048)),
		f.add(t, 200, withCPU(3000, 50), withRSSPages(500), withComm("cache"), withUID(1000), withDisk(1024, 512)),
	}

	cfg := testConfig(f.write(t))
	cfg.TopN = 10
	cfg.UpdateInterval = time.Hour
	cfg.EnableDiskIO = true
	cfg.EnablePorts = true
	cfg.MetricSchema = config.SchemaV1
	c := newTestCollector(t, cfg, f.source(t))

	if err := c.collect(); err != nil {
		t.Fatalf("collect 1: %v", err)
	}
	for _, e := range entries {
		e.utime += 200
	}
	f.setCPULineTotal(101000, 4)
	f.write(t)
	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("collect 2: %v", err)
	}

	mfs, _ := gather(t, c)
	got := map[string]string{}
	for _, mf := range mfs {
		if _, ok := v1Golden[mf.GetName()]; !ok {
			continue
		}
		if len(mf.GetMetric()) == 0 {
			t.Errorf("%s: no series emitted; fixture should produce values for it", mf.GetName())
			continue
		}
		var names []string
		for _, lp := range mf.GetMetric()[0].GetLabel() {
			names = append(names, lp.GetName())
		}
		sort.Strings(names)
		got[mf.GetName()] = strings.Join(names, ",")
	}

	for name, want := range v1Golden {
		if got[name] != want {
			t.Errorf("%s labels changed:\n got: %s\nwant: %s", name, got[name], want)
		}
	}

	// The v1 metric *names* are equally part of the contract, including the fact that
	// disk metrics are NOT renamed to _total in v1 (that happens only in v2).
	families := map[string]bool{}
	for _, mf := range mfs {
		families[mf.GetName()] = true
	}
	for _, name := range []string{
		"proc_process_top_cpu_percent", "proc_process_top_memory_bytes",
		"proc_process_top_disk_read_bytes", "proc_process_top_disk_write_bytes",
		"proc_processes_scraped_total", "proc_scrape_duration_seconds", "proc_scrape_errors_total",
	} {
		if !families[name] {
			t.Errorf("v1 metric %s is missing; renaming or dropping it breaks existing dashboards", name)
		}
	}
	for _, name := range []string{"proc_process_top_disk_read_bytes_total", "proc_process_info"} {
		if families[name] {
			t.Errorf("%s must not appear in schema v1 (it is v2-only)", name)
		}
	}
}

// TestSchemaV2IsStableAndAdditive checks the opt-in schema: identity-only labels on the
// value metrics, volatile attributes moved to proc_process_info, and the new series
// names that come with the counter rename.
func TestSchemaV2IsStableAndAdditive(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	entries := []*procFixtureEntry{
		f.add(t, 300, withCPU(5000, 100), withRSSPages(1000), withComm("svc"),
			withListener(4242, 8080), withDisk(4096, 2048)),
	}

	cfg := testConfig(f.write(t))
	cfg.TopN = 10
	cfg.UpdateInterval = time.Hour
	cfg.EnableDiskIO = true
	cfg.EnablePorts = true
	cfg.MetricSchema = config.SchemaV2
	c := newTestCollector(t, cfg, f.source(t))

	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}
	for _, e := range entries {
		e.utime += 200
	}
	f.setCPULineTotal(101000, 4)
	f.write(t)
	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("collect 2: %v", err)
	}

	mfs, _ := gather(t, c)
	byName := familiesByNameMap(mfs)

	for _, name := range []string{
		"proc_process_top_cpu_percent", "proc_process_top_memory_bytes",
		"proc_process_top_disk_read_bytes_total", "proc_process_top_disk_write_bytes_total",
	} {
		mf := byName[name]
		if mf == nil {
			t.Fatalf("%s missing in v2", name)
		}
		var names []string
		for _, lp := range mf.GetMetric()[0].GetLabel() {
			names = append(names, lp.GetName())
		}
		sort.Strings(names)
		if j := strings.Join(names, ","); j != "hostname,pid" {
			t.Errorf("%s: v2 labels must be identity-only, got %s", name, j)
		}
	}

	// Counter semantics must be declared, otherwise rate() over the series is wrong.
	if mf := byName["proc_process_top_disk_read_bytes_total"]; mf != nil {
		if mf.GetType() != dto.MetricType_COUNTER {
			t.Errorf("v2 disk read metric should be a COUNTER, got %v", mf.GetType())
		}
	}

	info := byName["proc_process_info"]
	if info == nil {
		t.Fatal("proc_process_info missing in v2")
	}
	var infoNames []string
	for _, lp := range info.GetMetric()[0].GetLabel() {
		infoNames = append(infoNames, lp.GetName())
	}
	sort.Strings(infoNames)
	wantInfo := "command,container_id,full_path,hostname,pid,ports,rank_cpu,rank_disk_read,rank_disk_write,rank_mem,runtime,user"
	if j := strings.Join(infoNames, ","); j != wantInfo {
		t.Errorf("proc_process_info labels:\n got: %s\nwant: %s", j, wantInfo)
	}

	if byName["proc_process_start_time_seconds"] == nil {
		t.Error("proc_process_start_time_seconds missing in v2; it is what makes PID reuse visible")
	}
}

func familiesByNameMap(mfs []*dto.MetricFamily) map[string]*dto.MetricFamily {
	m := make(map[string]*dto.MetricFamily, len(mfs))
	for _, mf := range mfs {
		m[mf.GetName()] = mf
	}
	return m
}
