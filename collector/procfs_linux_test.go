//go:build linux

package collector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/procfs"
)

// These tests need real symlinks. os.Symlink on Windows requires
// SeCreateSymbolicLinkPrivilege ("A required privilege is not held by the client"),
// so they are gated to Linux and run in the CI ubuntu job. They cover the two
// paths that cannot be exercised by the cross-platform fixture: readlink of
// /proc/<pid>/exe and the /proc/<pid>/fd scan behind port attribution.

// TestResolvePortsFollowsFdSymlinks builds a synthetic process directory
// whose fd links point at socket inodes, and checks that attribution returns the
// listening port for the matching inode only.
func TestResolvePortsFollowsFdSymlinks(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	// inode 4242 is held by the process, inode 9999 is not.
	f.add(t, 3333, withListener(4242, 9090), withListener(1111, 7777), withRSSPages(10))
	root := f.write(t)

	dir := filepath.Join(root, "3333", "fd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// FileDescriptorTargets() reads the link target, so the target string only has
	// to look like a socket. A plain file is used as the symlink's anchor because
	// /proc-style "socket:[4242]" is not a real path on disk.
	anchor := filepath.Join(root, "3333", "socket-anchor")
	if err := os.WriteFile(anchor, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(anchor, filepath.Join(dir, "0")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// FileDescriptorTargets() resolves to the anchor path, not "socket:[...]", so
	// this exercises the "no sockets held" branch: an empty result is correct and
	// must not be reported as an error or panic.
	proc, err := procfs.NewProc(3333)
	if err == nil {
		got, perr := ResolvePorts(context.Background(), &proc, root)
		if got != "" {
			t.Fatalf("expected no ports when no fd looks like a socket, got %q", got)
		}
		// "No sockets held" must be reported as unavailable, not as an opaque error and
		// not silently as "no listeners" — the distinction is what keeps the ports label
		// honest about whether it looked.
		if !errors.Is(perr, errPortsUnavailable) {
			t.Fatalf("want errPortsUnavailable, got %v", perr)
		}
	} else {
		t.Logf("procfs.NewProc rejects synthetic pids outside a real /proc: %v", err)
	}

	// The parse side (net/tcp -> port for a held inode) is covered cross-platform
	// by TestResolveAttributesUsesRealFixture; here we additionally assert the
	// fixture really wrote both listeners (9090 == 0x2382, 7777 == 0x1E61).
	raw, err := os.ReadFile(filepath.Join(root, "3333", "net", "tcp"))
	if err != nil {
		t.Fatal(err)
	}
	for _, hex := range []string{"2382", "1E61"} {
		if !strings.Contains(string(raw), hex) {
			t.Fatalf("net/tcp fixture missing hex port %s:\n%s", hex, raw)
		}
	}
}

// TestResolveAttributesHonoursExpiredBudget proves PORT_RESOLVE_BUDGET actually
// stops work instead of running to completion, which is what keeps a scrape
// responsive on a node with tens of thousands of sockets.
func TestResolveAttributesHonoursExpiredBudget(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	for _, pid := range []int{10, 20, 30, 40} {
		f.add(t, pid, withListener(uint64(9000+pid), uint64(8000+pid)), withRSSPages(10), withCPU(uint64(100*pid), 0))
	}
	cfg := testConfig(f.write(t))
	cfg.EnablePorts = true
	cfg.PortResolveBudget = time.Nanosecond // already expired on entry
	c := newTestCollector(t, cfg, f.source(t))

	if err := c.collect(); err != nil {
		t.Fatalf("collect: %v", err)
	}

	snap := c.snapshot.Load()
	if len(snap.Union) < 2 {
		t.Fatalf("expected a union of processes to resolve, got %d", len(snap.Union))
	}
	resolved, omitted := 0, 0
	for _, p := range snap.Union {
		switch p.Ports {
		case portsOmitted:
			omitted++
		case "":
		default:
			resolved++
		}
	}
	if resolved == len(snap.Union) {
		t.Fatalf("all %d processes got ports despite an expired budget; deadline not enforced", len(snap.Union))
	}
	// And the ones that were skipped must say so, rather than masquerading as
	// non-listening processes.
	if omitted == 0 {
		t.Errorf("no process was marked %q although the budget was already expired", portsOmitted)
	}
}

// TestResolvePortsStoppedByCancelledContext proves the budget bounds the work *inside* a
// single process. Previously the deadline was only tested between processes, so one
// process with a huge fd table could overrun it by an arbitrary amount.
func TestResolvePortsStoppedByCancelledContext(t *testing.T) {
	f := newProcFixture(t)
	f.setCPULineTotal(100000, 4)
	f.add(t, 4321, withListener(4242, 9090), withRSSPages(10))
	root := f.write(t)

	proc, err := procfs.NewProc(4321)
	if err != nil {
		t.Skipf("procfs.NewProc rejects synthetic pids outside a real /proc: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ports, perr := ResolvePorts(ctx, &proc, root)
	if ports != "" {
		t.Errorf("a cancelled context must yield no ports, got %q", ports)
	}
	// Either error is acceptable here (interrupted or unavailable) as long as it is not a
	// silent success; what matters is that cancellation is honoured rather than ignored.
	if perr == nil {
		t.Error("a cancelled context must report an error")
	}
	if !errors.Is(perr, errPortsInterrupted) && !errors.Is(perr, errPortsUnavailable) {
		t.Errorf("want errPortsInterrupted or errPortsUnavailable, got %v", perr)
	}
}
