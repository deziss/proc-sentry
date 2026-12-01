package collector

import (
	"testing"
	"time"
)

// TestStatlessProcessNeverEntersLedger pins the unknownStarttime guard.
//
// When /proc/<pid>/stat cannot be read but /proc/<pid>/status can, the process is still
// worth reporting (identity and RSS came from status), but its cumulative CPU ticks are
// unknown, so it must not enter the CPU ledger.
//
// The guard in collect() was dead code. ReadProcess left Key at its zero value, and that
// zero value was {PID: 0, Starttime: 0} — the PID field of the *key* was never set either,
// so every stat-less process on the node collapsed onto a single shared ledger entry.
// Nothing could ever look that key up again (a real process always has a nonzero
// starttime), so the entry was inert rather than wrong. The defect was therefore latent,
// not user-visible: it made the guard decorative and the ledger dishonest about holding
// only known tick counts. Pinning it here is what stops a future change from relying on
// the ledger containing trustworthy samples.
func TestStatlessProcessNeverEntersLedger(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 700, withComm("has-stat"), withCPU(500, 10), withRSSPages(100))
	f.add(t, 701, withComm("no-stat-a"), withRSSPages(200), withoutStat())
	f.add(t, 702, withComm("no-stat-b"), withRSSPages(300), withoutStat())
	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = time.Hour
	c := newTestCollector(t, cfg, f.source(t))

	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	var statless []*Process
	for _, p := range c.snapshot.Load().Samples {
		if p.PID == 701 || p.PID == 702 {
			statless = append(statless, p)
		}
	}
	if len(statless) != 2 {
		t.Fatalf("processes readable via status must still be reported when stat fails, got %d", len(statless))
	}
	for _, p := range statless {
		if p.Key.Starttime != unknownStarttime {
			t.Errorf("pid %d: stat-less process must carry unknownStarttime, got Key %+v", p.PID, p.Key)
		}
		if p.Key.PID != uint64(p.PID) {
			t.Errorf("pid %d: Key.PID must identify the process, got %+v", p.PID, p.Key)
		}
	}
	// The two stat-less processes must not share an identity, which is what the zero
	// value used to guarantee.
	if statless[0].Key == statless[1].Key {
		t.Errorf("stat-less pids %d and %d share ledger key %+v", statless[0].PID, statless[1].PID, statless[0].Key)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range statless {
		if _, in := c.ledger[p.Key]; in {
			t.Errorf("pid %d: a process with no tick count must not be in the ledger", p.PID)
		}
	}
	if _, in := c.ledger[ProcessKey{}]; in {
		t.Error("the zero ledger key must never be used")
	}

	// The guard must not be over-broad: a process whose stat read fine is still tracked.
	tracked := false
	for k := range c.ledger {
		if k.PID == 700 {
			tracked = true
		}
	}
	if !tracked {
		t.Error("a process with a readable stat must still be entered into the ledger")
	}
}

// TestStatRecoveryWithholdsOneInterval states what the guard costs, so the trade is
// explicit rather than accidental: excluding a process from the ledger for one pass means
// the next pass has no baseline and reports no CPU for it. Withholding is correct — the
// alternative is inventing a baseline — but it is a real consequence and should not be
// discovered later as a mystery gap in a dashboard.
func TestStatRecoveryWithholdsOneInterval(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	e := f.add(t, 703, withComm("flaky"), withRSSPages(100), withoutStat())
	cfg := testConfig(f.write(t))
	cfg.UpdateInterval = time.Hour
	c := newTestCollector(t, cfg, f.source(t))

	if err := c.collect(); err != nil {
		t.Fatalf("collect 1: %v", err)
	}

	// stat comes back carrying a large lifetime total. The correct answer for this
	// interval is "unknown", because no baseline exists.
	e.skipStat = false
	e.utime, e.stime = 500000, 50000
	f.setCPULineTotal(101000, 4)
	f.write(t)
	c.src = f.source(t)

	if err := c.collect(); err != nil {
		t.Fatalf("collect 2: %v", err)
	}
	p := findPID(t, c.snapshot.Load().Samples, 703)

	if p.CPUValid {
		t.Errorf("the first pass after stat recovers has no baseline and must withhold CPU, got %.2f%%", p.CPUPct)
	}

	// One more pass and CPU must come back, so the withholding is one interval and not a
	// permanent blind spot.
	e.utime += 1000
	f.setCPULineTotal(102000, 4)
	f.write(t)
	c.src = f.source(t)
	if err := c.collect(); err != nil {
		t.Fatalf("collect 3: %v", err)
	}
	p = findPID(t, c.snapshot.Load().Samples, 703)
	if !p.CPUValid {
		t.Fatalf("CPU must resume one interval after recovery: %+v", p)
	}
	// 1000 ticks of 1000 total = 100% of all 4 cores.
	if p.CPUPct < 395 || p.CPUPct > 405 {
		t.Errorf("CPU after recovery = %.2f%%, want ~400%% (4 cores x 100%%)", p.CPUPct)
	}
}

func findPID(t testing.TB, ps []*Process, pid int) *Process {
	t.Helper()
	for _, p := range ps {
		if p.PID == pid {
			return p
		}
	}
	t.Fatalf("pid %d missing from snapshot", pid)
	return nil
}
