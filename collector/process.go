package collector

import (
	"os"
	"strconv"

	"github.com/deziss/proc-sentry/container"
	"github.com/deziss/proc-sentry/internal"
	"github.com/prometheus/procfs"
)

var pageSize = float64(os.Getpagesize())

// Process holds the metrics for a single process at a single instant.
//
// Ownership: a Process is built by the collection loop and is immutable once its
// containing Snapshot has been published. Collect() must never write to a field of a
// Process reachable from the published snapshot — doing so is the data race this
// project previously had on Ports.
type Process struct {
	Key ProcessKey

	PID         int
	User        string
	Command     string
	Runtime     string
	ContainerID string

	CPUPct    float64
	CPUValid  bool    // false when no delta was computable (first pass, PID reuse, bad system delta)
	MemRSS    float64 // bytes (RSS)
	DiskRead  float64 // bytes, cumulative since process start (counter semantics)
	DiskWrite float64
	Ticks     float64 // cumulative CPU seconds

	Ports    string
	FullPath string

	// ranks is the 1-based rank in each dimension (order: DimNames), 0 when not ranked.
	// It is written before the snapshot is published, never from the scrape path.
	ranks [dimCount]int

	// StartTimeSeconds is the absolute process start time (unix seconds). It makes
	// PID reuse visible to queries and is exported as proc_process_start_time_seconds.
	StartTimeSeconds float64

	ProcfsProc *procfs.Proc
}

// ReadProcess extracts metrics from a procfs process entry.
//
// Reads are tolerated individually: /proc/<pid>/stat and /proc/<pid>/status routinely
// fail for processes that are exiting, and dropping the process entirely loses exactly
// the memory-hungry processes the Top-MEM list exists to surface. A process is only
// skipped when neither stat nor status could be read, since at that point there is no
// identity to report.
//
// userMap may be nil, in which case UIDs are reported numerically.
func ReadProcess(p procfs.Proc, userMap *internal.UserMap, enableDiskIO bool) (*Process, error) {
	stat, statErr := p.Stat()
	status, statusErr := p.NewStatus()

	if statErr != nil && statusErr != nil {
		return nil, statErr
	}

	proc := &Process{PID: p.PID, ProcfsProc: &p}

	if statErr == nil {
		proc.Key = ProcessKey{PID: uint64(p.PID), Starttime: stat.Starttime}
		proc.Ticks = stat.CPUTime()
		proc.MemRSS = float64(stat.RSS) * pageSize
		// procfs computes StartTime() from the boot time; it is only used as an
		// informational label, so a failure here is not fatal.
		if ts, err := stat.StartTime(); err == nil {
			proc.StartTimeSeconds = ts
		}
	} else {
		// Ticks are unknown, so this process must not enter the CPU ledger: a delta
		// computed against a bogus baseline is worse than no delta. Without this the
		// guard in collect() never fired, because Starttime stayed at its zero value.
		proc.Key = ProcessKey{PID: uint64(p.PID), Starttime: unknownStarttime}
	}

	uid := "0"
	if statusErr == nil && len(status.UIDs) > 0 {
		uid = strconv.FormatUint(status.UIDs[0], 10)
	}
	proc.User = sanitizeLabel(userMap.Resolve(uid), maxUserLen)

	// comm is capped at 15 bytes by the kernel but is arbitrary bytes, so it must be
	// sanitised: an invalid UTF-8 value would otherwise panic metric construction.
	if cmd, err := p.Comm(); err == nil && cmd != "" {
		proc.Command = sanitizeLabel(cmd, maxCommandLen)
	} else {
		proc.Command = "unknown"
	}

	if enableDiskIO {
		if io, err := p.IO(); err == nil {
			proc.DiskRead = float64(io.ReadBytes)
			proc.DiskWrite = float64(io.WriteBytes)
		}
	}

	if ci := container.Detect(p); ci.Runtime != "" {
		proc.Runtime = ci.Runtime
		proc.ContainerID = sanitizeLabel(ci.ContainerID, maxContainerID)
	} else {
		proc.Runtime = "host"
	}

	return proc, nil
}
