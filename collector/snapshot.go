package collector

import (
	"sort"
	"time"
)

// Dimension names used for the proc_processes_selected{metric} label and for rank
// columns in proc_process_info.
const (
	DimCPU       = "cpu"
	DimMemory    = "memory"
	DimDiskRead  = "disk_read"
	DimDiskWrite = "disk_write"
	dimCount     = 4
)

// unknownStarttime marks a process whose /proc/<pid>/stat could not be read, so it
// still has a unique identity within the pass (PIDs are unique in a /proc listing).
// Such a process is never entered in the CPU ledger, since it has no cumulative ticks.
const unknownStarttime = ^uint64(0)

// Snapshot is the immutable, published result of one collection pass.
//
// The collection loop is the only writer of Process values; it publishes a fully
// assembled Snapshot through an atomic pointer and never mutates it afterwards. Because
// ranking and expensive attribute resolution are finished before publication, Collect()
// is a pure read: no /proc access and no writes, which is what removes the previous data
// race on Process.Ports.
type Snapshot struct {
	Samples []*Process

	Sequence    uint64
	CollectedAt time.Time

	Scanned   int
	Collected int

	ByRuntime  map[string]int
	DeltaState DeltaState

	// Lists[i] is the ranked top list for dimension i (dimension order is DimNames).
	// The 1-based rank of a process in dimension i is its index+1 in Lists[i], also
	// recorded in Process.ranks.
	Lists [dimCount][]*Process
	// Union is every process selected by at least one dimension, sorted by PID for a
	// deterministic emission order.
	Union []*Process
	// Counts[i] is how many processes were emitted for dimension i (non-zero values only).
	Counts [dimCount]int
}

// Indexes into Lists and Process.ranks, matching DimNames order.
const (
	DimIndexCPU       = 0
	DimIndexMemory    = 1
	DimIndexDiskRead  = 2
	DimIndexDiskWrite = 3
)

// DimNames is the canonical dimension order shared by Lists and Counts.
var DimNames = [dimCount]string{DimCPU, DimMemory, DimDiskRead, DimDiskWrite}

// age returns how long ago the snapshot was published.
func (s *Snapshot) age(now time.Time) time.Duration {
	if s == nil {
		return time.Duration(1 << 62)
	}
	return now.Sub(s.CollectedAt)
}

// processValue extracts the ranking value for dimension i.
func processValue(p *Process, i int) float64 {
	switch i {
	case 0:
		return p.CPUPct
	case 1:
		return p.MemRSS
	case 2:
		return p.DiskRead
	default:
		return p.DiskWrite
	}
}

// rankDimensions builds the ranked top list for each dimension, records each selected
// process's ranks, and returns the union of selected processes.
//
// Only processes with a non-zero value are ranked, matching the emission rule that a zero
// value is not exported. Ties are broken by PID and start time so ranking is stable
// across passes and independent of the order /proc happened to list processes in.
//
// Deduplication is by pointer identity: within one pass each process is exactly one
// *Process, whereas ProcessKey can be unset for a process whose /proc/<pid>/stat could
// not be read.
func rankDimensions(list []*Process, topN int) (lists [dimCount][]*Process, union []*Process, counts [dimCount]int) {
	seen := make(map[*Process]bool, dimCount*topN)

	for i := 0; i < dimCount; i++ {
		candidates := make([]*Process, 0, len(list))
		for _, p := range list {
			if processValue(p, i) > 0 {
				candidates = append(candidates, p)
			}
		}
		sort.SliceStable(candidates, func(a, b int) bool {
			va, vb := processValue(candidates[a], i), processValue(candidates[b], i)
			if va != vb {
				return va > vb
			}
			if candidates[a].PID != candidates[b].PID {
				return candidates[a].PID < candidates[b].PID
			}
			return candidates[a].Key.Starttime < candidates[b].Key.Starttime
		})

		n := topN
		if n > len(candidates) {
			n = len(candidates)
		}
		// Copy so each dimension owns its slice.
		lists[i] = append(make([]*Process, 0, n), candidates[:n]...)
		counts[i] = n

		for rank, p := range lists[i] {
			p.ranks[i] = rank + 1
			if !seen[p] {
				seen[p] = true
				union = append(union, p)
			}
		}
	}

	sort.Slice(union, func(a, b int) bool {
		if union[a].PID != union[b].PID {
			return union[a].PID < union[b].PID
		}
		return union[a].Key.Starttime < union[b].Key.Starttime
	})
	return lists, union, counts
}

// SelectTopN returns the union of top-N processes across CPU, Memory, DiskRead,
// DiskWrite. At most 4*topN unique processes are returned.
//
