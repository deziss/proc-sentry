package collector

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/prometheus/procfs"
)

const tcpListen = 10 // 0x0A = TCP_LISTEN state

// fdPollInterval is how many file descriptors are walked between cancellation
// checks. Walking a large fd table (a busy proxy holds 10^5 fds) is the slow
// part of port resolution, so a deadline is meaningless unless it is checked
// inside that loop rather than only between processes.
const fdPollInterval = 256

// The two sentinels split "nothing to report" from "we failed to report":
//
//   - errPortsUnavailable means the answer is legitimately empty, either because the
//     process holds no sockets or because we are not permitted to look (/proc/<pid>/fd
//     is owner-readable, so this is the normal case for a non-root exporter). The ports
//     label stays empty, which is stable and costs no error budget.
//   - errPortsInterrupted, and any non-sentinel error, mean we could not produce an
//     answer. Those must not look like "no listeners" — see portsOmitted.
var (
	errPortsUnavailable = errors.New("listening ports unavailable")
	errPortsInterrupted = errors.New("port resolution interrupted")
)

// ResolvePorts returns a process's LISTEN ports as a comma-separated,
// de-duplicated, ascending string such as "80,443".
//
// ctx bounds the work: the fd walk and both net tables are cancellation-aware,
// so one pathological process cannot overrun the caller's budget.
//
// The error matters as much as the string:
//
//   - (ports, nil)	               - the listeners were enumerated
//   - ("", errPortsUnavailable)     - reachable process with no listeners
//   - ("", errPortsInterrupted)     - ctx expired part-way through
//   - ("", other)	               - the procfs read failed
//
// /proc/<pid>/net/tcp is that process's own network namespace, and procfs
// resolves /proc/<pid>/fd/* relative to the process root, which is how a
// container's listeners are read from the host.
func ResolvePorts(ctx context.Context, p *procfs.Proc, procFSPath string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%w: %w", errPortsInterrupted, err)
	}

	fds, err := p.FileDescriptorTargets()
	if err != nil {
		// Neither of these is a fault worth spending error budget on, and both are
		// routine:
		//   - ENOENT: the process vanished between the readdir and this read. Ordinary
		//     churn on a busy host, and already counted by the process_read stage.
		//   - EPERM/EACCES: /proc/<pid>/fd is owner-readable, so an exporter that is not
		//     root (and not granted PTRACE) sees this for essentially every process on the
		//     node. Counting it would leave
		//     rate(proc_scrape_errors_total{stage="port_resolve"}) firing permanently on a
		//     healthy exporter, which trains people to ignore the alert.
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return "", errPortsUnavailable
		}
		return "", fmt.Errorf("failed to list fds of pid %d: %w", p.PID, err)
	}
	if len(fds) == 0 {
		return "", errPortsUnavailable
	}

	inodes := make(map[uint64]struct{})
	for i, fd := range fds {
		if i%fdPollInterval == 0 {
			if err := ctx.Err(); err != nil {
				return "", fmt.Errorf("%w: %w", errPortsInterrupted, err)
			}
		}
		if !strings.HasPrefix(fd, socketPrefix) {
			continue
		}
		inodeStr := strings.TrimSuffix(strings.TrimPrefix(fd, socketPrefix), "]")
		if inode, convErr := strconv.ParseUint(inodeStr, 10, 64); convErr == nil {
			inodes[inode] = struct{}{}
		}
	}
	if len(inodes) == 0 {
		return "", errPortsUnavailable
	}

	netFS, err := procfs.NewFS(filepath.Join(procFSPath, strconv.Itoa(p.PID)))
	if err != nil {
		return "", fmt.Errorf("failed to open procfs for pid %d: %w", p.PID, err)
	}

	var ports []uint64
	tables := []struct {
		load func() (procfs.NetTCP, error)
		name string
	}{
		{netFS.NetTCP, "net/tcp"},
		{netFS.NetTCP6, "net/tcp6"},
	}
	for _, tbl := range tables {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("%w: %w", errPortsInterrupted, err)
		}
		table, err := tbl.load()
		if err != nil {
			return "", fmt.Errorf("failed to read %s of pid %d: %w", tbl.name, p.PID, err)
		}
		for _, conn := range table {
			if conn.St != tcpListen || conn.LocalPort <= 0 {
				continue
			}
			if _, ok := inodes[conn.Inode]; ok {
				ports = append(ports, conn.LocalPort)
			}
		}
	}
	if len(ports) == 0 {
		return "", errPortsUnavailable
	}
	return joinPorts(ports), nil
}

const socketPrefix = "socket:["

// joinPorts de-duplicates and ascending-sorts so the label is stable across
// scrapes; an unordered map walk would mint a new series every pass.
func joinPorts(ports []uint64) string {
	seen := make(map[uint64]struct{}, len(ports))
	unique := ports[:0]
	for _, port := range ports {
		if _, ok := seen[port]; ok {
			continue
		}
		seen[port] = struct{}{}
		unique = append(unique, port)
	}
	sort.Slice(unique, func(i, j int) bool { return unique[i] < unique[j] })

	var b strings.Builder
	for i, port := range unique {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(port, 10))
	}
	return b.String()
}
