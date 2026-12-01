package collector

import (
	"log"
	"math"
	"sync"
	"time"
)

// finite reports whether v is safe to export. MustNewConstMetric/NewConstMetric accept
// NaN and ±Inf, so a degenerate sample would otherwise reach Prometheus as a value that
// breaks queries and alerting.
func finite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// throttledLogger limits how often one class of recurring error is logged.
//
// Without this, a systemic failure (a permission problem that affects every process)
// produces one log line per process per interval — roughly 10,000 lines every few
// seconds on a busy node, which turns the log into the outage. The first occurrence of a
// class is logged immediately; further ones are summarised once per interval.
type throttledLogger struct {
	interval time.Duration

	mu       sync.Mutex
	records  map[string]*throttleRecord
	suppress map[string]int
}

type throttleRecord struct {
	last  time.Time
	sup   int
	since time.Time
}

func newThrottledLogger(interval time.Duration) *throttledLogger {
	return &throttledLogger{
		interval: interval,
		records:  make(map[string]*throttleRecord),
		suppress: make(map[string]int),
	}
}

// log records an error of the given class, possibly deferring it into a summary.
func (t *throttledLogger) log(class string, err error) {
	if err == nil {
		return
	}

	now := time.Now()

	t.mu.Lock()
	rec, ok := t.records[class]
	if !ok {
		t.records[class] = &throttleRecord{last: now, since: now}
		t.mu.Unlock()
		log.Printf("ERROR [%s]: %v", class, err)
		return
	}

	if now.Sub(rec.last) < t.interval {
		rec.sup++
		t.mu.Unlock()
		return
	}

	suppressed := rec.sup
	rec.last = now
	rec.sup = 0
	rec.since = now
	t.mu.Unlock()

	if suppressed > 0 {
		log.Printf("ERROR [%s]: %v (suppressed %d similar messages in the last %s)", class, err, suppressed, t.interval)
		return
	}
	log.Printf("ERROR [%s]: %v", class, err)
}

// suppressed returns how many messages of a class are currently pending, for tests.
func (t *throttledLogger) suppressed(class string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec, ok := t.records[class]; ok {
		return rec.sup
	}
	return 0
}
