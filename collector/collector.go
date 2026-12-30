package collector

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/deziss/proc-sentry/config"
	"github.com/deziss/proc-sentry/internal"
	"github.com/prometheus/client_golang/prometheus"
)

// v1LabelNames is today's label set, kept byte-compatible so the shipped Grafana
// dashboards keep working. It is deliberately volatile: rank, ports and full_path are
// part of series identity, so a process that changes rank or opens another listener
// creates a new time series.
var v1LabelNames = []string{"pid", "user", "command", "runtime", "rank", "hostname", "container_id", "ports", "full_path"}

// v2LabelNames is schema-stable: identity labels only, so rank/port/path changes create
// no new series. Volatile attributes move to proc_process_info.
var v2LabelNames = []string{"pid", "hostname"}

// v1InfoLabelNames is the info-metric label set for v2, where volatile attributes live
// alongside stable rank columns.
var v1InfoLabelNames = []string{
	"pid", "hostname", "user", "command", "runtime",
	"rank_cpu", "rank_mem", "rank_disk_read", "rank_disk_write",
	"container_id", "ports", "full_path",
}

// portsOmitted is the ports label value used when a process's listeners could not be
// enumerated within PORT_RESOLVE_BUDGET. It must not be the empty string: in schema v1
// ports is part of series identity, and "" is exactly what a process with no listeners
// reports. Reusing it would silently re-identify a listening process as a non-listening
// one for as long as the budget stayed exhausted, splitting its series in two.
const portsOmitted = "?"

// errorStages is every stage value proc_scrape_errors_total can carry. It is pre-seeded
// at zero on construction (an unobserved CounterVec emits no series at all, so a
// stage that has never fired makes the whole family vanish and any absent()-based alert
// fire on a healthy exporter) and is the input to TestEveryErrorStageIsEmitted, which
// fails if a stage is incremented somewhere that is not listed here.
var errorStages = []string{
	"collect",
	"metric_build",
	"port_resolve",
	"process_read",
}

// ProcCollector implements prometheus.Collector, so no Reset() is needed and the
// reset/scrape race class cannot reappear.
//
// Concurrency contract (violating it is how defects F-01 and F-13 were introduced):
//   - the collection loop (Run/collect) is the ONLY writer of Process fields and of the
//     tick ledger;
//   - it publishes an immutable *Snapshot through an atomic pointer;
//   - Collect() loads the snapshot and emits. It performs no /proc reads and writes no
//     field reachable from the snapshot.
type ProcCollector struct {
	cfg     *config.Config
	userMap *internal.UserMap
	src     procSource

	// Loop-private. Never touched by the scrape path.
	mu          sync.Mutex
	lastSysTime float64
	haveSysTime bool
	ledger      map[ProcessKey]tickSample
	sequence    uint64

	snapshot atomic.Pointer[Snapshot]

	// Health, written by the loop, read by the probe handlers and by Collect.
	healthMu sync.RWMutex
	// lastLoopStart is the heartbeat: it is stamped just before every pass is *started*,
	// not when one finishes. That asymmetry is the whole point — a pass that blocks
	// forever never finishes, and a health check based only on completion (or on failure
	// counts) reports a wedged exporter as healthy indefinitely.
	lastLoopStart       time.Time
	lastSuccessAt       time.Time
	consecutiveFailures int
	loopStalledLogged   atomic.Bool

	// Descriptors.
	cpuDesc       *prometheus.Desc
	memDesc       *prometheus.Desc
	diskReadDesc  *prometheus.Desc
	diskWriteDesc *prometheus.Desc
	totalDesc     *prometheus.Desc
	selectedDesc  *prometheus.Desc
	infoDesc      *prometheus.Desc
	startTimeDesc *prometheus.Desc

	snapshotAgeDesc   *prometheus.Desc
	lastSuccessDesc   *prometheus.Desc
	failuresDesc      *prometheus.Desc
	deltaStateDesc    *prometheus.Desc
	stalledDesc       *prometheus.Desc
	loopHeartbeatDesc *prometheus.Desc
	buildInfoDesc     *prometheus.Desc

	// Self-monitoring state.
	duration     prometheus.Histogram
	errorCount   *prometheus.CounterVec
	panics       *prometheus.CounterVec
	logThrottle  *throttledLogger
	portsTruncat atomic.Bool
}

// Build metadata, surfaced as proc_exporter_build_info. main sets these from its own
// -ldflags-injected values; the defaults keep the metric well-formed for tests.
var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

// SetBuildInfo records the build metadata reported by proc_exporter_build_info. It must
// be called before the collector is registered.
func SetBuildInfo(v, c, d string) {
	if v != "" {
		version = v
	}
	if c != "" {
		commit = c
	}
	if d != "" {
		buildDate = d
	}
}

// NewProcCollector builds a collector that reads the proc filesystem at cfg.ProcFSPath.
func NewProcCollector(cfg *config.Config, userMap *internal.UserMap) (*ProcCollector, error) {
	src, err := newRealSource(cfg.ProcFSPath)
	if err != nil {
		return nil, fmt.Errorf("initializing procfs at %s: %w", cfg.ProcFSPath, err)
	}
	return newWithSource(cfg, userMap, src), nil
}

func newWithSource(cfg *config.Config, userMap *internal.UserMap, src procSource) *ProcCollector {
	labels := v1LabelNames
	if cfg.MetricSchema == config.SchemaV2 {
		labels = v2LabelNames
	}

	c := &ProcCollector{
		cfg:     cfg,
		userMap: userMap,
		src:     src,
		ledger:  make(map[ProcessKey]tickSample),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "proc_scrape_duration_seconds",
			Help:    "Duration of a /proc collection pass in seconds",
			Buckets: prometheus.DefBuckets,
		}),
		errorCount: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "proc_scrape_errors_total",
			Help: "Total collection and metric-build errors, by stage",
		}, []string{"stage"}),
		panics: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "proc_scrape_panics_total",
			Help: "Panics recovered during collection or metric emission, by site",
		}, []string{"where"}),
		logThrottle: newThrottledLogger(30 * time.Second),

		cpuDesc: prometheus.NewDesc("proc_process_top_cpu_percent",
			"Top processes by CPU percentage (per core scale, 100% = 1 core)", labels, nil),
		memDesc: prometheus.NewDesc("proc_process_top_memory_bytes",
			"Top processes by RSS Memory in bytes", labels, nil),
		diskReadDesc: prometheus.NewDesc(diskReadName(cfg),
			"Top processes by cumulative disk read bytes", labels, nil),
		diskWriteDesc: prometheus.NewDesc(diskWriteName(cfg),
			"Top processes by cumulative disk write bytes", labels, nil),
		totalDesc: prometheus.NewDesc("proc_processes_scraped_total",
			"Number of processes read in the last collection pass", []string{"runtime"}, nil),
		selectedDesc: prometheus.NewDesc("proc_processes_selected",
			"Number of processes emitted per ranking dimension", []string{"metric"}, nil),
		infoDesc: prometheus.NewDesc("proc_process_info",
			"Attributes of the selected processes (value is always 1)", v1InfoLabelNames, nil),
		startTimeDesc: prometheus.NewDesc("proc_process_start_time_seconds",
			"Process start time in unix seconds (makes PID reuse visible)", []string{"pid", "hostname"}, nil),

		snapshotAgeDesc: prometheus.NewDesc("proc_exporter_snapshot_age_seconds",
			"Seconds since the last successful /proc collection", nil, nil),
		lastSuccessDesc: prometheus.NewDesc("proc_exporter_last_scrape_success",
			"1 if the last collection pass succeeded, else 0", nil, nil),
		failuresDesc: prometheus.NewDesc("proc_exporter_consecutive_failures",
			"Consecutive failed collection passes", nil, nil),
		deltaStateDesc: prometheus.NewDesc("proc_exporter_cpu_delta_state",
			"Whether CPU deltas were computable for the last pass (1 marks the active state)", []string{"state"}, nil),
		// Derived from the heartbeat rather than counted: a blocked pass cannot
		// increment anything, which is precisely why the failure counter misses it.
		stalledDesc: prometheus.NewDesc("proc_exporter_loop_stalled",
			"1 when the collection loop has not started a pass within the liveness stall timeout", nil, nil),
		loopHeartbeatDesc: prometheus.NewDesc("proc_exporter_loop_heartbeat_seconds",
			"Unix timestamp of the most recent start of a collection pass", nil, nil),
		buildInfoDesc: prometheus.NewDesc("proc_exporter_build_info",
			"Build information (value is always 1)", []string{"version", "commit", "date", "goversion"}, nil),
	}

	// Pre-seed every label value of the two CounterVecs at zero. An unobserved
	// CounterVec emits no series at all, and the previous implementation used plain
	// Counters, which always emit 0. Without this, `proc_scrape_errors_total` would
	// disappear from /metrics during normal operation and any absent()-based alert on
	// it would fire on a perfectly healthy exporter (schema v1 regression).
	for _, stage := range []string{"collect", "metric_build", "port_resolve", "process_read"} {
		c.errorCount.WithLabelValues(stage).Add(0)
	}
	for _, where := range []string{"collect", "loop"} {
		c.panics.WithLabelValues(where).Add(0)
	}

	return c
}

func diskReadName(cfg *config.Config) string {
	if cfg.MetricSchema == config.SchemaV2 {
		return "proc_process_top_disk_read_bytes_total"
	}
	return "proc_process_top_disk_read_bytes"
}

func diskWriteName(cfg *config.Config) string {
	if cfg.MetricSchema == config.SchemaV2 {
		return "proc_process_top_disk_write_bytes_total"
	}
	return "proc_process_top_disk_write_bytes"
}

// Describe implements prometheus.Collector. Self-monitoring metrics are described here
// as well, so registry consistency checking covers them; they used to be registered
// separately from main, which kept them outside that check.
func (c *ProcCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		c.cpuDesc, c.memDesc, c.diskReadDesc, c.diskWriteDesc, c.totalDesc, c.selectedDesc,
		c.infoDesc, c.startTimeDesc, c.snapshotAgeDesc, c.lastSuccessDesc,
		c.failuresDesc, c.deltaStateDesc, c.buildInfoDesc,
	} {
		ch <- d
	}
	c.duration.Describe(ch)
	c.errorCount.Describe(ch)
	c.panics.Describe(ch)
	for _, d := range []*prometheus.Desc{
		c.snapshotAgeDesc, c.lastSuccessDesc, c.failuresDesc, c.deltaStateDesc,
		c.stalledDesc, c.loopHeartbeatDesc, c.buildInfoDesc,
	} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
//
// client_golang runs each collector's Collect in its own goroutine and does not recover
// panics there, and promhttp in the pinned version offers no recovery hook either, so a
// panic here would terminate the process. Everything that can fail is therefore either
// contained by the deferred recover below or non-panicking (NewConstMetric with error
// accounting instead of MustNewConstMetric).
func (c *ProcCollector) Collect(ch chan<- prometheus.Metric) {
	defer func() {
		if r := recover(); r != nil {
			c.panics.WithLabelValues("collect").Inc()
			log.Printf("CRITICAL: recovered panic while serving metrics: %v", r)
		}
	}()

	c.duration.Collect(ch)
	c.errorCount.Collect(ch)
	c.panics.Collect(ch)
	c.send(ch, c.buildInfoDesc, prometheus.GaugeValue, 1, version, commit, buildDate, runtime.Version())

	snap := c.snapshot.Load()

	// Stall state is re-derived here rather than cached: it becomes true by the sheer
	// passage of time, with no goroutine available to observe it, because the one
	// goroutine that could is the one that is blocked.
	c.healthMu.RLock()
	failures := c.consecutiveFailures
	lastOK := c.lastSuccessAt
	stalled, heartbeat, stallAge := 0.0, 0.0, time.Duration(0)
	if !c.lastLoopStart.IsZero() {
		stallAge = time.Since(c.lastLoopStart)
		heartbeat = float64(c.lastLoopStart.Unix())
		if stallAge > c.cfg.StallTimeout() {
			stalled = 1
		}
	}
	c.healthMu.RUnlock()

	if stalled == 1 {
		// Outside the read lock: noteLoopStall takes the write lock.
		c.noteLoopStall(stallAge)
	}

	lastSuccess := 0.0
	if failures == 0 && !lastOK.IsZero() {
		lastSuccess = 1
	}
	c.send(ch, c.lastSuccessDesc, prometheus.GaugeValue, lastSuccess)
	c.send(ch, c.failuresDesc, prometheus.GaugeValue, float64(failures))
	c.send(ch, c.stalledDesc, prometheus.GaugeValue, stalled)
	c.send(ch, c.loopHeartbeatDesc, prometheus.GaugeValue, heartbeat)

	if snap == nil {
		return
	}

	c.send(ch, c.snapshotAgeDesc, prometheus.GaugeValue, snap.age(time.Now()).Seconds())

	for _, state := range []DeltaState{DeltaOK, DeltaFirstPass, DeltaUnavailable} {
		v := 0.0
		if snap.DeltaState == state {
			v = 1
		}
		c.send(ch, c.deltaStateDesc, prometheus.GaugeValue, v, state.String())
	}

	for runtimeName, n := range snap.ByRuntime {
		c.send(ch, c.totalDesc, prometheus.GaugeValue, float64(n), runtimeName)
	}
	for i, name := range DimNames {
		c.send(ch, c.selectedDesc, prometheus.GaugeValue, float64(snap.Counts[i]), name)
	}

	// Disk values are cumulative bytes since process start, so they are counters even
	// though a process restart resets them; exporting them as gauges made rate() wrong.
	c.emitDimension(ch, snap, 0, c.cpuDesc, prometheus.GaugeValue)
	c.emitDimension(ch, snap, 1, c.memDesc, prometheus.GaugeValue)
	c.emitDimension(ch, snap, 2, c.diskReadDesc, prometheus.CounterValue)
	c.emitDimension(ch, snap, 3, c.diskWriteDesc, prometheus.CounterValue)

	if c.cfg.MetricSchema == config.SchemaV2 {
		c.emitInfoMetrics(ch, snap)
	}
}

// emitDimension writes one top-N metric family. In v1 the rank is a label, so the rank
// comes from the list position; in v2 the label set is identity-only and ranks are
// exported through proc_process_info instead.
func (c *ProcCollector) emitDimension(ch chan<- prometheus.Metric, snap *Snapshot, dim int, desc *prometheus.Desc, valueType prometheus.ValueType) {
	for i, p := range snap.Lists[dim] {
		v := processValue(p, dim)
		if v == 0 {
			continue
		}
		if dim == 0 && !p.CPUValid {
			// No computable delta for this interval: withhold rather than guess.
			continue
		}
		if !finite(v) {
			c.errorCount.WithLabelValues("metric_build").Inc()
			continue
		}

		lv := []string{strconv.Itoa(p.PID), c.cfg.Hostname}
		if c.cfg.MetricSchema != config.SchemaV2 {
			lv = []string{
				strconv.Itoa(p.PID), p.User, p.Command, p.Runtime, strconv.Itoa(i + 1),
				c.cfg.Hostname, p.ContainerID, p.Ports, p.FullPath,
			}
		}
		c.send(ch, desc, valueType, v, lv...)
	}
}

func (c *ProcCollector) emitInfoMetrics(ch chan<- prometheus.Metric, snap *Snapshot) {
	for _, p := range snap.Union {
		c.send(ch, c.infoDesc, prometheus.GaugeValue, 1,
			strconv.Itoa(p.PID), c.cfg.Hostname, p.User, p.Command, p.Runtime,
			rankLabel(p.ranks[0]), rankLabel(p.ranks[1]), rankLabel(p.ranks[2]), rankLabel(p.ranks[3]),
			p.ContainerID, p.Ports, p.FullPath)
		c.send(ch, c.startTimeDesc, prometheus.GaugeValue, p.StartTimeSeconds,
			strconv.Itoa(p.PID), c.cfg.Hostname)
	}
}

// send emits a const metric, counting and logging a build failure instead of panicking.
func (c *ProcCollector) send(ch chan<- prometheus.Metric, desc *prometheus.Desc, valueType prometheus.ValueType, value float64, labelValues ...string) {
	m, err := prometheus.NewConstMetric(desc, valueType, value, labelValues...)
	if err != nil {
		c.errorCount.WithLabelValues("metric_build").Inc()
		c.logThrottle.log("metric_build", fmt.Errorf("building %s: %w", desc, err))
		return
	}
	ch <- m
}

// rankLabel reports an empty string for "not ranked in this dimension".
func rankLabel(r int) string {
	if r == 0 {
		return ""
	}
	return strconv.Itoa(r)
}

// Health is the snapshot of exporter self-state that the probe handlers use.
type Health struct {
	HasSnapshot         bool
	SnapshotAge         time.Duration
	ConsecutiveFailures int
	Sequence            uint64
	ReadinessTimeout    time.Duration
	LivenessThreshold   int

	// LoopStallAge is how long ago the loop last *started* a pass. Zero before the
	// first pass. LoopStalled is it measured against StallTimeout.
	LoopStallAge time.Duration
	LoopStalled  bool
	StallTimeout time.Duration
}

// Ready reports whether the collection loop has published a fresh snapshot.
func (h Health) Ready() bool {
	return h.HasSnapshot &&
		h.SnapshotAge <= h.ReadinessTimeout &&
		h.ConsecutiveFailures < h.LivenessThreshold
}

// Live reports whether the process should be restarted.
//
// Two independent ways to be unhealthy, because they have different causes:
// the loop can keep *failing* (consecutive failures) or it can stop making any
// progress at all (stall). Only the first was detectable originally, and it misses the
// worse case: a pass blocked in an uninterruptible read never returns, so it is never
// counted as a failure, the ticker never fires again, and the exporter serves frozen
// metrics behind a permanently green /healthz.
func (h Health) Live() bool {
	return h.ConsecutiveFailures < h.LivenessThreshold && !h.LoopStalled
}

// Published returns the most recent published snapshot, or nil before the first pass. The
// snapshot is immutable, so a reader needs no lock; a reader must not write to it. Reading
// it does not touch /proc.
func (c *ProcCollector) Published() *Snapshot { return c.snapshot.Load() }

// Health returns the current self-state.
func (c *ProcCollector) Health() Health {
	now := time.Now()
	h := Health{
		ReadinessTimeout:  c.cfg.ReadinessTimeout(),
		LivenessThreshold: c.cfg.LivenessFailures,
		StallTimeout:      c.cfg.StallTimeout(),
	}

	c.healthMu.RLock()
	h.ConsecutiveFailures = c.consecutiveFailures
	if !c.lastLoopStart.IsZero() {
		h.LoopStallAge = now.Sub(c.lastLoopStart)
		h.LoopStalled = h.LoopStallAge > h.StallTimeout
	}
	c.healthMu.RUnlock()

	// Deliberately outside the read lock: a wedged exporter's /healthz is polled every
	// few seconds by kubelet, which is the most reliable thing to log the stall from,
	// but noteLoopStall takes the write lock.
	if h.LoopStalled {
		c.noteLoopStall(h.LoopStallAge)
	}

	if snap := c.snapshot.Load(); snap != nil {
		h.HasSnapshot = true
		h.SnapshotAge = snap.age(time.Now())
		h.Sequence = snap.Sequence
	}
	return h
}

// Run starts the background collection loop and blocks until stop is closed.
func (c *ProcCollector) Run(stop <-chan struct{}) {
	// Collect the first pass immediately so a scrape right after start sees a snapshot
	// (with no CPU values, since a delta needs two samples).
	c.markLoopIteration()
	c.collectSafe()

	ticker := time.NewTicker(c.cfg.UpdateInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			c.markLoopIteration()
			c.collectSafe()
		}
	}
}

// markLoopIteration stamps the liveness heartbeat. Called before the pass, not after:
// see the comment on ProcCollector.lastLoopStart.
func (c *ProcCollector) markLoopIteration() {
	c.healthMu.Lock()
	c.lastLoopStart = time.Now()
	c.healthMu.Unlock()

	// Log the transition back to health too, otherwise an operator sees the gauge drop
	// to 0 with no record of when the loop recovered.
	if c.loopStalledLogged.Swap(false) {
		log.Printf("INFO: collection loop resumed after a stall of at least %s", c.cfg.StallTimeout())
	}
}

// noteLoopStall logs once per stall episode. The stall itself is exposed as a gauge
// rather than a counter because a blocked pass cannot increment anything.
func (c *ProcCollector) noteLoopStall(age time.Duration) {
	if c.loopStalledLogged.CompareAndSwap(false, true) {
		log.Printf("CRITICAL: collection loop has not started a pass in %s (stall timeout %s); "+
			"a /proc read is probably blocked on a hung mount. Reporting not-live so the process is restarted.",
			age, c.cfg.StallTimeout())
	}
}

func (c *ProcCollector) collectSafe() {
	defer func() {
		if r := recover(); r != nil {
			c.panics.WithLabelValues("loop").Inc()
			c.recordFailure()
			log.Printf("CRITICAL: recovered panic in collection loop: %v", r)
		}
	}()

	start := time.Now()
	err := c.collect()
	c.duration.Observe(time.Since(start).Seconds())

	if err != nil {
		c.recordFailure()
		c.errorCount.WithLabelValues("collect").Inc()
		c.logThrottle.log("collect", err)
		return
	}
	c.recordSuccess()
}

func (c *ProcCollector) recordFailure() {
	c.healthMu.Lock()
	c.consecutiveFailures++
	c.healthMu.Unlock()
}

func (c *ProcCollector) recordSuccess() {
	c.healthMu.Lock()
	c.consecutiveFailures = 0
	c.lastSuccessAt = time.Now()
	c.healthMu.Unlock()
}

// collect performs one /proc pass and publishes a new snapshot.
func (c *ProcCollector) collect() error {
	stat, err := c.src.FS().Stat()
	if err != nil {
		return fmt.Errorf("could not read system stat: %w", err)
	}

	// Guest time is excluded so that the denominator matches the numerator's accounting;
	// see systemTimeSeconds.
	currSysTime := systemTimeSeconds(
		stat.CPUTotal.User, stat.CPUTotal.Nice, stat.CPUTotal.System,
		stat.CPUTotal.Idle, stat.CPUTotal.Iowait, stat.CPUTotal.IRQ,
		stat.CPUTotal.SoftIRQ, stat.CPUTotal.Steal)

	numCPUs := float64(len(stat.CPU))
	if numCPUs == 0 {
		numCPUs = 1
	}

	procs, err := c.src.AllProcs()
	if err != nil {
		return fmt.Errorf("could not read processes: %w", err)
	}

	c.mu.Lock()
	prevTicks := c.ledger
	lastSys := c.lastSysTime
	haveSys := c.haveSysTime
	c.mu.Unlock()

	sysDiff := currSysTime - lastSys
	deltaState := DeltaOK
	switch {
	case !haveSys || sysDiff <= 0:
		if !haveSys {
			deltaState = DeltaFirstPass
		} else {
			// Clock step, suspend/resume or a /proc/stat anomaly. Withhold CPU values for
			// this interval instead of dividing by a fabricated denominator.
			deltaState = DeltaUnavailable
		}
	}

	parsed := make([]*Process, 0, len(procs))
	newLedger := make(map[ProcessKey]tickSample, len(procs))
	byRuntime := make(map[string]int, 4)
	var readErrs int

	for i := range procs {
		p, err := ReadProcess(procs[i], c.userMap, c.cfg.EnableDiskIO)
		if err != nil {
			// Individual processes vanishing mid-read is normal on a busy host; count
			// them and move on rather than failing the whole pass.
			readErrs++
			continue
		}

		// The ledger must be seeded on every pass, including the first, otherwise there is
		// never a previous sample and CPU is permanently unavailable.
		if p.Key.Starttime != unknownStarttime {
			cur := tickSample{ticks: p.Ticks}
			if deltaState == DeltaOK {
				prev, ok := prevTicks[p.Key]
				if pct, ok2 := computeCPUPercent(prev, ok, cur, sysDiff, numCPUs); ok2 {
					p.CPUPct, p.CPUValid = pct, true
				}
			}
			newLedger[p.Key] = cur
		}

		byRuntime[p.Runtime]++
		parsed = append(parsed, p)
	}

	if readErrs > 0 {
		c.errorCount.WithLabelValues("process_read").Add(float64(readErrs))
		c.logThrottle.log("process_read",
			fmt.Errorf("%d of %d processes could not be read", readErrs, len(procs)))
	}

	lists, union, counts := rankDimensions(parsed, c.cfg.TopN)

	// Expensive attributes are resolved here — never in Collect() — and only for the
	// processes that will actually be exported.
	c.resolveAttributes(union, time.Now().Add(c.cfg.PortResolveBudget))

	snap := &Snapshot{
		Samples:     parsed,
		Sequence:    c.nextSequence(),
		CollectedAt: time.Now(),
		Scanned:     len(procs),
		Collected:   len(parsed),
		ByRuntime:   byRuntime,
		DeltaState:  deltaState,
		Lists:       lists,
		Union:       union,
		Counts:      counts,
	}
	c.snapshot.Store(snap)

	c.mu.Lock()
	c.ledger = newLedger
	c.lastSysTime = currSysTime
	c.haveSysTime = true
	c.mu.Unlock()

	return nil
}

func (c *ProcCollector) nextSequence() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sequence++
	return c.sequence
}

// resolveAttributes fills in the label attributes that need extra /proc reads, bounded by
// deadline.
//
// The bound has to cover *all* of the work, including the readlink of /proc/<pid>/exe and
// the walk of /proc/<pid>/fd inside a single process, or it bounds nothing: one process
// holding a hundred thousand descriptors used to be able to overrun the budget by an
// arbitrary amount while every inter-process check reported success.
//
// The deadline is a parameter rather than being read from the clock inside the loop so
// that the budget behaviour is testable without sleeping.
func (c *ProcCollector) resolveAttributes(union []*Process, deadline time.Time) {
	if len(union) == 0 {
		return
	}

	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	// skipped counts processes whose ports we could not enumerate this pass, so the
	// error counter can report *how many* were dropped. A transition-only Inc() stepped
	// once at startup and then stayed flat forever, which meant the documented
	// rate(proc_scrape_errors_total{stage="port_resolve"}) alert could never fire on an
	// exporter that was permanently over budget — the exact situation it exists for.
	var skipped int
	var omitted bool

	for _, p := range union {
		if p.ProcfsProc == nil {
			continue
		}

		// Listening ports first: they are the more valuable attribute, and deciding
		// them puts the deadline check before the expensive work rather than after it.
		switch {
		case !c.cfg.EnablePorts:
			p.Ports = ""
		case !time.Now().Before(deadline):
			// Out of budget. This is "unknown", not "no listeners" — see portsOmitted.
			p.Ports = portsOmitted
			omitted = true
			skipped++
		default:
			ports, err := ResolvePorts(ctx, p.ProcfsProc, c.cfg.ProcFSPath)
			switch {
			case err == nil:
				p.Ports = sanitizeLabel(ports, maxPortsLen)
			case errors.Is(err, errPortsUnavailable):
				// Genuinely no listeners: the empty label is correct and stable.
				p.Ports = ""
			case errors.Is(err, errPortsInterrupted):
				// One process's fd table blew the budget; stop paying for the rest.
				p.Ports = portsOmitted
				omitted = true
				skipped++
				c.logThrottle.log("port_resolve",
					fmt.Errorf("pid %d: port resolution stopped after the %s budget", p.PID, c.cfg.PortResolveBudget))
			default:
				p.Ports = portsOmitted
				omitted = true
				skipped++
				c.logThrottle.log("port_resolve", fmt.Errorf("pid %d: %w", p.PID, err))
			}
		}

		// The readlink of /proc/<pid>/exe is part of the same budget. It used to run for
		// every process with no deadline check at all, which meant the budget did not
		// bound the function its own name refers to.
		if !time.Now().Before(deadline) {
			p.FullPath = p.Command
			continue
		}
		if path, pathErr := p.ProcfsProc.Executable(); pathErr == nil && path != "" {
			p.FullPath = sanitizeLabel(path, maxPathLen)
		} else {
			// Fall back to comm so the label is never empty (previous behaviour).
			p.FullPath = p.Command
		}
	}

	if skipped > 0 {
		c.errorCount.WithLabelValues("port_resolve").Add(float64(skipped))
	}
	if omitted != c.portsTruncat.Swap(omitted) {
		if omitted {
			log.Printf("WARNING: port resolution exceeded its %s budget; ports label set to %q for %d process(es)",
				c.cfg.PortResolveBudget, portsOmitted, skipped)
		} else {
			log.Printf("INFO: port resolution is within budget again")
		}
	}
}
