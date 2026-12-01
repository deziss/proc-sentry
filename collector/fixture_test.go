package collector

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/procfs"
)

// The fixtures below exist because procfs happily parses a synthetic /proc tree: on
// non-Linux systems procfs.IsMounted reports a plain directory as a real proc mount, and
// FS.AllProcs() is just a listing of numeric directory names. That makes every
// collection path testable from Windows and macOS, which matters because the race
// detector and real /proc semantics are Linux-only.
//
// Two details cost real debugging time and are encoded here rather than rediscovered:
//
//   - /proc/<pid>/status uses "Uid:" and "Gid:" with a lowercase "id". Writing "UID:"
//     parses as zeros without any error.
//   - /proc/<pid>/stat needs the full 52-field layout. With a short line, Proc.Stat()
//     returns io.EOF and an empty Comm, so the process silently disappears.

// procFixture accumulates processes and writes them as a synthetic /proc tree.
type procFixture struct {
	root      string
	cpuLine   string
	procs     []*procFixtureEntry
	seq       int
	nextStart uint64
}

type procFixtureEntry struct {
	pid       int
	utime     uint64
	stime     uint64
	starttime uint64
	rssPages  uint64
	uid       uint64
	comm      string // raw bytes; may be invalid UTF-8
	cgroup    string

	readBytes  uint64
	writeBytes uint64

	// listenPorts maps a socket inode to a local TCP port for <pid>/net/tcp.
	listenPorts map[uint64]uint64

	skipStat   bool
	skipStatus bool
	skipIO     bool
	skipComm   bool
}

// procFixtureOption customises one process.
type procFixtureOption func(*procFixtureEntry)

func withCPU(utime, stime uint64) procFixtureOption {
	return func(e *procFixtureEntry) { e.utime, e.stime = utime, stime }
}
func withStarttime(st uint64) procFixtureOption {
	return func(e *procFixtureEntry) { e.starttime = st }
}
func withRSSPages(pages uint64) procFixtureOption {
	return func(e *procFixtureEntry) { e.rssPages = pages }
}
func withUID(uid uint64) procFixtureOption {
	return func(e *procFixtureEntry) { e.uid = uid }
}
func withComm(comm string) procFixtureOption {
	return func(e *procFixtureEntry) { e.comm = comm }
}
func withCgroup(path string) procFixtureOption {
	return func(e *procFixtureEntry) { e.cgroup = path }
}
func withDisk(readBytes, writeBytes uint64) procFixtureOption {
	return func(e *procFixtureEntry) { e.readBytes, e.writeBytes = readBytes, writeBytes }
}
func withListener(inode, port uint64) procFixtureOption {
	return func(e *procFixtureEntry) {
		if e.listenPorts == nil {
			e.listenPorts = map[uint64]uint64{}
		}
		e.listenPorts[inode] = port
	}
}

// withoutStat / withoutStatus / withoutIO / withoutComm simulate a process that vanishes
// partway through being read.
func withoutStat() procFixtureOption   { return func(e *procFixtureEntry) { e.skipStat = true } }
func withoutStatus() procFixtureOption { return func(e *procFixtureEntry) { e.skipStatus = true } }
func withoutIO() procFixtureOption     { return func(e *procFixtureEntry) { e.skipIO = true } }
func withoutComm() procFixtureOption   { return func(e *procFixtureEntry) { e.skipComm = true } }

// newProcFixture returns a fixture rooted in a temp dir with a two-CPU aggregate line.
func newProcFixture(t testing.TB) *procFixture {
	t.Helper()
	root := filepath.Join(t.TempDir(), "proc")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir fixture root: %v", err)
	}
	f := &procFixture{
		root: root,
		// Two CPU lines: user=100 nice=10 system=50 idle=1000 iowait=5 irq=0
		// softirq=0 steal=0 guest=0 guest_nice=0. No guest time by default.
		cpuLine:   "cpu  100 10 50 1000 5 0 0 0 0 0\ncpu0 50 5 25 500 2 0 0 0 0 0\ncpu1 50 5 25 500 3 0 0 0 0 0\n",
		nextStart: 1000,
	}
	return f
}

// withCPULine replaces the aggregate cpu lines; used to exercise guest time and
// non-advancing system time.
func (f *procFixture) withCPULine(line string) *procFixture {
	f.cpuLine = line
	return f
}

// add registers a process. Start times default to distinct values so that identities do
// not collide.
func (f *procFixture) add(t testing.TB, pid int, opts ...procFixtureOption) *procFixtureEntry {
	t.Helper()
	f.seq++
	e := &procFixtureEntry{
		pid:       pid,
		rssPages:  100,
		uid:       0,
		comm:      fmt.Sprintf("proc%d", pid),
		starttime: f.nextStart,
	}
	f.nextStart += 100
	for _, o := range opts {
		o(e)
	}
	f.procs = append(f.procs, e)
	return e
}

// remove drops a process from the tree, simulating exit. The next write() deletes its
// directory, so AllProcs() stops listing it.
func (f *procFixture) remove(pid int) {
	for i, e := range f.procs {
		if e.pid == pid {
			f.procs = append(f.procs[:i], f.procs[i+1:]...)
			return
		}
	}
}

// setCPULineTotal rewrites the aggregate cpu line so that its guest-excluded total equals
// totalTicks, and emits `cores` per-cpu lines. Advancing this value between write() calls
// is how tests advance system time by an exact amount.
// setCPULineTotal writes an aggregate `cpu` line plus one line per core.
//
// numCPUs in the collector is len(stat.CPU), and procfs indexes CPU by processor
// (measured against procfs v0.19.2), so `cpu` + `cpu0..cpu3` yields len(CPU)==4 — the
// aggregate line goes to stat.CPUTotal, not into the slice. `cores` here is therefore
// the value the collector will divide by.
func (f *procFixture) setCPULineTotal(totalTicks uint64, cores int) {
	var b strings.Builder
	fmt.Fprintf(&b, "cpu  %d 0 0 0 0 0 0 0 0 0\n", totalTicks)
	per := totalTicks / uint64(cores)
	for i := 0; i < cores; i++ {
		fmt.Fprintf(&b, "cpu%d %d 0 0 0 0 0 0 0 0 0\n", i, per)
	}
	f.cpuLine = b.String()
}

// write materialises the tree and returns the fixture root path. Call it again after
// mutating entries to produce the "next interval" tree: the directory is reused, so
// /proc/<pid> content updates in place.
func (f *procFixture) write(t testing.TB) string {
	t.Helper()

	// btime is needed for ProcStat.StartTime(); Proc.Stat() fails without it.
	if err := os.WriteFile(filepath.Join(f.root, "stat"), []byte(f.cpuLine+"btime 1700000000\n"), 0o644); err != nil {
		t.Fatalf("write stat: %v", err)
	}

	// Prune processes that exited since the last write, so AllProcs() matches f.procs.
	live := make(map[string]bool, len(f.procs))
	for _, e := range f.procs {
		live[strconv.Itoa(e.pid)] = true
	}
	if entries, err := os.ReadDir(f.root); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			if _, err := strconv.Atoi(ent.Name()); err != nil {
				continue
			}
			if !live[ent.Name()] {
				if err := os.RemoveAll(filepath.Join(f.root, ent.Name())); err != nil {
					t.Fatalf("prune %s: %v", ent.Name(), err)
				}
			}
		}
	}

	for _, e := range f.procs {
		dir := filepath.Join(f.root, strconv.Itoa(e.pid))
		if err := os.MkdirAll(filepath.Join(dir, "net"), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}

		if !e.skipStat {
			if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(e.statLine()), 0o644); err != nil {
				t.Fatalf("write %s/stat: %v", dir, err)
			}
		} else if err := os.Remove(filepath.Join(dir, "stat")); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s/stat: %v", dir, err)
		}

		if !e.skipStatus {
			if err := os.WriteFile(filepath.Join(dir, "status"), []byte(e.statusLine()), 0o644); err != nil {
				t.Fatalf("write %s/status: %v", dir, err)
			}
		} else if err := os.Remove(filepath.Join(dir, "status")); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s/status: %v", dir, err)
		}

		if !e.skipComm {
			writeRaw(t, filepath.Join(dir, "comm"), e.comm)
		}

		if !e.skipIO {
			io := fmt.Sprintf("rchar: 0\nwchar: 0\nsyscr: 0\nsyscw: 0\nread_bytes: %d\nwrite_bytes: %d\ncancelled_write_bytes: 0\n",
				e.readBytes, e.writeBytes)
			if err := os.WriteFile(filepath.Join(dir, "io"), []byte(io), 0o644); err != nil {
				t.Fatalf("write %s/io: %v", dir, err)
			}
		}

		if e.cgroup != "" {
			// cgroup v2 style single line.
			if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::"+e.cgroup+"\n"), 0o644); err != nil {
				t.Fatalf("write %s/cgroup: %v", dir, err)
			}
		}

		if len(e.listenPorts) > 0 {
			if err := os.WriteFile(filepath.Join(dir, "net", "tcp"), []byte(e.netTCPLine()), 0o644); err != nil {
				t.Fatalf("write %s/net/tcp: %v", dir, err)
			}
		}
	}

	return f.root
}

// statLine renders a realistic 52-field /proc/<pid>/stat.
//
// Field positions that matter to procfs (1-based, after the comm field which may contain
// spaces): state=3, ppid=4, utime=14, stime=15, starttime=22, vsize=23, rss=24.
func (e *procFixtureEntry) statLine() string {
	// procfs parses comm between the first '(' and the last ')'.
	fields := make([]string, 52)
	fields[0] = strconv.Itoa(e.pid)
	fields[1] = "(" + safeCommForStat(e.comm) + ")"
	fields[2] = "S"  // state
	fields[3] = "1"  // ppid
	fields[4] = "1"  // pgrp
	fields[5] = "1"  // session
	fields[6] = "-1" // tty_nr
	fields[7] = "0"  // tpgid
	fields[8] = "0"  // flags
	fields[9] = "0"  // minflt
	fields[10] = "0" // cminflt
	fields[11] = "0" // majflt
	fields[12] = "0" // cmajflt
	fields[13] = strconv.FormatUint(e.utime, 10)
	fields[14] = strconv.FormatUint(e.stime, 10)
	fields[15] = "0" // cutime
	fields[16] = "0" // cstime
	fields[17] = "0" // priority
	fields[18] = "0" // nice
	fields[19] = "1" // num_threads
	fields[20] = "0" // itrealvalue
	fields[21] = strconv.FormatUint(e.starttime, 10)
	fields[22] = "8290304" // vsize
	fields[23] = strconv.FormatUint(e.rssPages, 10)
	for i := 24; i < len(fields); i++ {
		fields[i] = "0"
	}
	fields[51] = "38" // rt_priority-ish tail; any value keeps the line 52 fields long
	return strings.Join(fields, " ") + "\n"
}

func safeCommForStat(comm string) string {
	// Keep the parenthesised comm field parseable: no parentheses inside.
	r := strings.NewReplacer("(", "[", ")", "]")
	c := comm
	if len(c) > 15 {
		c = c[:15]
	}
	return r.Replace(c)
}

func (e *procFixtureEntry) statusLine() string {
	return fmt.Sprintf("Name:\t%s\nUmask:\t0022\nState:\tS (sleeping)\nTgid:\t%d\n"+
		"Pid:\t%d\nPPid:\t1\nTracerPid:\t0\n"+
		"Uid:\t%d\t%d\t%d\t%d\n"+
		"Gid:\t%d\t%d\t%d\t%d\n"+
		"FDSize:\t256\nGroups:\t\nVmPeak:\t   10000 kB\nVmRSS:\t%d kB\nThreads:\t1\n",
		safeCommForStat(e.comm), e.pid, e.pid,
		e.uid, e.uid, e.uid, e.uid,
		e.uid, e.uid, e.uid, e.uid,
		e.rssPages*4)
}

// netTCPLine renders /proc/<pid>/net/tcp with one LISTEN (state 0A) row per configured
// inode:port pair. local_address is "hexIP:hexPORT" with the port in host byte order.
func (e *procFixtureEntry) netTCPLine() string {
	var b strings.Builder
	b.WriteString("  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n")
	sl := 0
	for inode, port := range e.listenPorts {
		b.WriteString(fmt.Sprintf("   %d: 0100007F:%04X 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 %d 1 0 10 0\n",
			sl, port, inode))
		sl++
	}
	return b.String()
}

func writeRaw(t testing.TB, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// source returns a procSource over the written tree, so the collector can be driven from
// fixtures without touching global state.
func (f *procFixture) source(t testing.TB) procSource {
	t.Helper()
	fs, err := procfs.NewFS(f.write(t))
	if err != nil {
		t.Fatalf("procfs.NewFS: %v", err)
	}
	return &fixtureSource{fs: fs}
}

type fixtureSource struct{ fs procfs.FS }

func (s *fixtureSource) FS() procfs.FS                    { return s.fs }
func (s *fixtureSource) AllProcs() ([]procfs.Proc, error) { return s.fs.AllProcs() }
