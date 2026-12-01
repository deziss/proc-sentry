package collector

import "math"

// DeltaState describes whether CPU percentages could be computed for an interval.
type DeltaState int

const (
	// DeltaOK means the system-time delta was usable.
	DeltaOK DeltaState = iota
	// DeltaFirstPass means no previous system-time sample existed yet.
	DeltaFirstPass
	// DeltaUnavailable means the system-time delta was non-positive (clock step,
	// suspend/resume, /proc/stat anomaly). Percentages are withheld rather than
	// guessed, so consumers can tell "idle" from "unknown".
	DeltaUnavailable
)

// String implements fmt.Stringer for metric labels.
func (d DeltaState) String() string {
	switch d {
	case DeltaOK:
		return "ok"
	case DeltaFirstPass:
		return "first_pass"
	case DeltaUnavailable:
		return "unavailable"
	default:
		return "unknown"
	}
}

// ProcessKey identifies a process across collection passes.
//
// Linux recycles PIDs, so the PID alone is not an identity: a new process at a
// recycled PID would otherwise be compared against the dead process's cumulative CPU
// ticks and report a meaningless percentage. Starttime (field 22 of
// /proc/<pid>/stat, clock ticks since boot) makes the pair unique in practice.
type ProcessKey struct {
	PID       uint64
	Starttime uint64
}

// tickSample is one CPU observation of a process.
type tickSample struct {
	ticks float64 // cumulative CPU seconds, from procfs.ProcStat.CPUTime()
}

// computeCPUPercent converts two cumulative CPU observations into a percentage on a
// per-core scale, where 100% is one fully busy core.
//
// prevOK must be true only when prev belongs to the *same* ProcessKey as cur; it is
// false for a first observation, in which case no percentage is reported (a delta
// needs two samples).
//
// sysDiffSeconds must be the delta of the guest-excluded system time (see
// systemTimeSeconds) and numCPUs the core count used for normalisation. When
// sysDiffSeconds is not positive the sample is withheld instead of being divided by a
// fabricated denominator: substituting 1 would turn an uncomputable sample into a
// large, plausible-looking number at exactly the moment the host is misbehaving.
func computeCPUPercent(prev tickSample, prevOK bool, cur tickSample, sysDiffSeconds, numCPUs float64) (float64, bool) {
	if !prevOK || sysDiffSeconds <= 0 || numCPUs <= 0 {
		return 0, false
	}

	diff := cur.ticks - prev.ticks
	if diff < 0 {
		// Cumulative CPU went backwards for the same identity: unknown, not zero.
		return 0, false
	}

	pct := (diff / sysDiffSeconds) * 100 * numCPUs
	if math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 {
		return 0, false
	}
	return pct, true
}

// systemTimeSeconds returns the total system CPU time from a /proc/stat aggregate,
// deliberately excluding guest time.
//
// procfs folds Guest and GuestNice into CPUTotal, while the per-process numerator
// (ProcStat.CPUTime, i.e. utime+stime) does not carry guest time — the kernel has
// already charged it to the VM's own utime. Using CPUTotal as the denominator would
// inflate it by the guest share and understate every percentage by that same share on
// any host running virtual machines.
func systemTimeSeconds(user, nice, system, idle, iowait, irq, softirq, steal float64) float64 {
	return user + nice + system + idle + iowait + irq + softirq + steal
}
