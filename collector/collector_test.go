package collector

import (
	"testing"
	"time"

	"github.com/deziss/proc-sentry/config"
	"github.com/deziss/proc-sentry/internal"
)

// testConfig returns a config pointing at nothing in particular; tests override the
// fields they care about.
func testConfig(root string) *config.Config {
	return &config.Config{
		Port:              "9105",
		TopN:              40,
		UpdateInterval:    50 * time.Millisecond,
		EnableDiskIO:      true,
		EnablePorts:       false,
		ProcFSPath:        root,
		PasswdPath:        "",
		Hostname:          "test-node",
		MetricSchema:      config.SchemaV1,
		PortResolveBudget: 500 * time.Millisecond,
		LivenessFailures:  3,
	}
}

func newTestCollector(t testing.TB, cfg *config.Config, src procSource) *ProcCollector {
	t.Helper()
	return newWithSource(cfg, internal.NewUserMap(""), src)
}

// TestFixtureHarnessParses is the smoke test for the synthetic /proc tree. procfs parses
// it on every OS, which is what makes the rest of this package's tests possible on
// Windows and macOS, where -race and real /proc are unavailable.
func TestFixtureHarnessParses(t *testing.T) {
	f := newProcFixture(t)
	f.add(t, 4242, withCPU(42, 8), withStarttime(5000), withRSSPages(200), withUID(1000), withComm("worker"))
	root := f.write(t)

	fs, err := newRealSource(root)
	if err != nil {
		t.Fatalf("newRealSource(%q): %v", root, err)
	}
	procs, err := fs.AllProcs()
	if err != nil {
		t.Fatalf("AllProcs: %v", err)
	}
	if len(procs) != 1 {
		t.Fatalf("expected 1 process, got %d", len(procs))
	}

	stat, err := procs[0].Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	// CPUTime() is (utime+stime)/userHZ with userHZ=100, i.e. seconds.
	if got := stat.CPUTime(); got != 0.5 {
		t.Errorf("CPUTime: want 0.5, got %v", got)
	}
	if stat.Starttime != 5000 {
		t.Errorf("Starttime: want 5000, got %d", stat.Starttime)
	}
	if stat.RSS != 200 {
		t.Errorf("RSS pages: want 200, got %d", stat.RSS)
	}
	// The 52-field stat layout is required; a short line makes Stat() return EOF.
	if stat.Comm != "worker" {
		t.Errorf("Comm: want worker, got %q", stat.Comm)
	}

	status, err := procs[0].NewStatus()
	if err != nil {
		t.Fatalf("NewStatus: %v", err)
	}
	// The file must say "Uid:" (lowercase id); "UID:" silently parses as zeros.
	if len(status.UIDs) == 0 || status.UIDs[0] != 1000 {
		t.Errorf("UIDs: want first=1000, got %v", status.UIDs)
	}

	io, err := procs[0].IO()
	if err != nil {
		t.Fatalf("IO: %v", err)
	}
	if io.ReadBytes != 0 {
		t.Errorf("read_bytes: want 0, got %d", io.ReadBytes)
	}
}

// TestFixtureHarnessNetTCP proves the per-process net view resolves listening ports from
// a fixture, i.e. that ResolvePorts' per-process procfs approach is testable.
func TestFixtureHarnessNetTCP(t *testing.T) {
	f := newProcFixture(t)
	e := f.add(t, 99, withListener(98765, 8081))
	root := f.write(t)

	fs, err := newRealSource(root)
	if err != nil {
		t.Fatalf("newRealSourceAt: %v", err)
	}
	procs, err := fs.AllProcs()
	if err != nil || len(procs) != 1 {
		t.Fatalf("AllProcs: %v (n=%d)", err, len(procs))
	}

	// Reuse the same helper the production code uses, but only the net part (fd
	// enumeration needs a real /proc, so assert on the parsed table directly).
	netFS, err := newRealSource(root + "/99")
	if err != nil {
		t.Fatalf("newRealSource(pid dir): %v", err)
	}
	tcp, err := netFS.FS().NetTCP()
	if err != nil {
		t.Fatalf("NetTCP: %v", err)
	}
	if len(tcp) != 1 {
		t.Fatalf("expected 1 tcp row, got %d", len(tcp))
	}
	if tcp[0].LocalPort != 8081 {
		t.Errorf("LocalPort: want 8081, got %d", tcp[0].LocalPort)
	}
	if tcp[0].Inode != 98765 {
		t.Errorf("Inode: want 98765, got %d", tcp[0].Inode)
	}
	if tcp[0].St != tcpListen {
		t.Errorf("State: want %d (LISTEN), got %d", tcpListen, tcp[0].St)
	}
	_ = e
}

// TestReadProcessPartialTolerance covers the all-or-nothing read defect: a process whose
// optional files are missing must still appear, otherwise the Top-MEM list loses exactly
// the processes that matter during memory pressure.
func TestReadProcessPartialTolerance(t *testing.T) {
	f := newProcFixture(t)
	f.add(t, 10, withComm("full"), withRSSPages(123), withUID(7), withDisk(11, 22))
	f.add(t, 11, withComm("noio"), withRSSPages(456), withUID(7), withoutIO())
	f.add(t, 12, withComm("nostat"), withRSSPages(789), withUID(7), withoutStat())
	f.add(t, 13, withComm("gone"), withoutStat(), withoutStatus())
	root := f.write(t)

	src := f.source(t)
	_ = src
	fs, err := newRealSource(root)
	if err != nil {
		t.Fatalf("newRealSourceAt: %v", err)
	}
	procs, err := fs.AllProcs()
	if err != nil {
		t.Fatalf("AllProcs: %v", err)
	}

	got := map[int]*Process{}
	for _, p := range procs {
		proc, err := ReadProcess(p, internal.NewUserMap(""), true)
		if err != nil {
			continue
		}
		got[proc.PID] = proc
	}

	if _, ok := got[10]; !ok {
		t.Error("pid 10 (complete fixture) missing")
	}
	if p, ok := got[11]; !ok {
		t.Error("pid 11 (no io file) missing; partial reads must be tolerated")
	} else if p.MemRSS == 0 {
		t.Error("pid 11 lost its RSS despite the io read failing")
	}
	if p, ok := got[12]; !ok {
		t.Error("pid 12 (no stat file) missing; status alone is enough identity")
	} else if p.PID != 12 {
		t.Errorf("pid 12: wrong PID %d", p.PID)
	}
	if p, ok := got[13]; ok {
		t.Errorf("pid 13 (no stat and no status) should be skipped, got %+v", p)
	}

	// User must never be empty.
	for pid, p := range got {
		if p.User == "" {
			t.Errorf("pid %d: empty user label", pid)
		}
	}
}

// TestProcessKeyFromStat confirms start time is captured alongside ticks, which is what
// makes PID reuse detectable.
func TestProcessKeyFromStat(t *testing.T) {
	f := newProcFixture(t)
	f.add(t, 777, withStarttime(31337))
	src := f.source(t)
	procs, err := src.AllProcs()
	if err != nil || len(procs) != 1 {
		t.Fatalf("AllProcs: %v (n=%d)", err, len(procs))
	}

	p, err := ReadProcess(procs[0], nil, false)
	if err != nil {
		t.Fatalf("ReadProcess: %v", err)
	}
	if p.Key != (ProcessKey{PID: 777, Starttime: 31337}) {
		t.Errorf("Key: want {777 31337}, got %+v", p.Key)
	}
}
