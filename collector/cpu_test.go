package collector

import (
	"math"
	"testing"
)

func TestComputeCPUPercent(t *testing.T) {
	tests := []struct {
		name    string
		prev    tickSample
		prevOK  bool
		cur     tickSample
		sysDiff float64
		numCPUs float64
		want    float64
		wantOK  bool
	}{
		{
			name: "single_core_burn_is_100_percent",
			prev: tickSample{ticks: 0}, prevOK: true,
			cur:     tickSample{ticks: 10},
			sysDiff: 100, numCPUs: 10, // 10 cores x 10 elapsed seconds = 100 core-seconds
			want: 100, wantOK: true,
		},
		{
			name: "half_a_core",
			prev: tickSample{ticks: 0}, prevOK: true,
			cur:     tickSample{ticks: 5},
			sysDiff: 100, numCPUs: 10,
			want: 50, wantOK: true,
		},
		{
			name: "multi_core_scaling_two_cores",
			prev: tickSample{ticks: 0}, prevOK: true,
			cur:     tickSample{ticks: 20},
			sysDiff: 100, numCPUs: 10,
			want: 200, wantOK: true,
		},
		{
			name: "first_observation_has_no_value",
			prev: tickSample{}, prevOK: false,
			cur:     tickSample{ticks: 100},
			sysDiff: 10, numCPUs: 4,
			want: 0, wantOK: false,
		},
		{
			name: "pid_reuse_does_not_inherit_ticks",
			// Old process at the same PID accumulated 5000s; the new process has 10s.
			// Because the ledger key differs, prevOK is false and nothing is reported
			// rather than a delta computed against an unrelated process.
			prev: tickSample{ticks: 5000}, prevOK: false,
			cur:     tickSample{ticks: 10},
			sysDiff: 10, numCPUs: 4,
			want: 0, wantOK: false,
		},
		{
			name: "non_positive_system_delta_withholds_value",
			prev: tickSample{ticks: 100}, prevOK: true,
			cur:     tickSample{ticks: 110},
			sysDiff: 0, numCPUs: 4,
			want: 0, wantOK: false,
		},
		{
			name: "negative_system_delta_withholds_value",
			prev: tickSample{ticks: 100}, prevOK: true,
			cur:     tickSample{ticks: 110},
			sysDiff: -3, numCPUs: 4,
			want: 0, wantOK: false,
		},
		{
			name: "cumulative_ticks_going_backwards_withholds_value",
			prev: tickSample{ticks: 100}, prevOK: true,
			cur:     tickSample{ticks: 50},
			sysDiff: 10, numCPUs: 4,
			want: 0, wantOK: false,
		},
		{
			name: "zero_core_count_is_rejected_not_divided_by",
			prev: tickSample{ticks: 0}, prevOK: true,
			cur:     tickSample{ticks: 5},
			sysDiff: 10, numCPUs: 0,
			want: 0, wantOK: false,
		},
		{
			name: "idle_process_is_zero",
			prev: tickSample{ticks: 42}, prevOK: true,
			cur:     tickSample{ticks: 42},
			sysDiff: 100, numCPUs: 8,
			want: 0, wantOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := computeCPUPercent(tt.prev, tt.prevOK, tt.cur, tt.sysDiff, tt.numCPUs)
			if ok != tt.wantOK {
				t.Fatalf("ok: want %v, got %v (value %v)", tt.wantOK, ok, got)
			}
			if !tt.wantOK {
				return
			}
			if math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("value: want %v, got %v", tt.want, got)
			}
			if !finite(got) {
				t.Errorf("value must be finite, got %v", got)
			}
		})
	}
}

// TestSystemTimeSecondsExcludesGuest pins the guest-time defect: procfs folds Guest and
// GuestNice into CPUTotal, so using CPUTotal as the denominator inflates it and understates
// every percentage by the guest share on a host running VMs.
func TestSystemTimeSecondsExcludesGuest(t *testing.T) {
	// A host where half the aggregate CPU time is guest time.
	const (
		user    = 100.0
		nice    = 0.0
		system  = 100.0
		idle    = 800.0
		iowait  = 0.0
		irq     = 0.0
		softirq = 0.0
		steal   = 0.0
		guest   = 1000.0 // time spent running virtual CPUs
	)

	guestFree := systemTimeSeconds(user, nice, system, idle, iowait, irq, softirq, steal)
	withGuestIncluded := guestFree + guest + guest // what CPUTotal would have reported

	if guestFree != 1000.0 {
		t.Fatalf("guest-free total: want 1000, got %v", guestFree)
	}
	if withGuestIncluded != 3000.0 {
		t.Fatalf("guest-inclusive total: want 3000, got %v", withGuestIncluded)
	}

	// A process burning 100 CPU-seconds while the guest-excluded aggregate advanced by
	// 1000 core-seconds on a 10-core host: 100/1000*100*10 = 100%, i.e. one full core.
	prev := tickSample{ticks: 0}
	cur := tickSample{ticks: 100}
	numCPUs := 10

	// Correct denominator => 100%.
	pct, ok := computeCPUPercent(prev, true, cur, guestFree, float64(numCPUs))
	if !ok || math.Abs(pct-100) > 1e-9 {
		t.Errorf("with guest excluded: want 100%%, got %v (ok=%v)", pct, ok)
	}

	// Inflated denominator => 33%, which is the bug this pins down.
	buggy, ok := computeCPUPercent(prev, true, cur, withGuestIncluded, float64(numCPUs))
	if !ok {
		t.Fatal("expected the inflated-denominator case to still compute a value")
	}
	if math.Abs(buggy-33.3333) > 0.01 {
		t.Errorf("expected the guest-influted denominator to understate CPU (~33%%), got %v", buggy)
	}
}

func TestDeltaStateString(t *testing.T) {
	cases := map[DeltaState]string{
		DeltaOK:          "ok",
		DeltaFirstPass:   "first_pass",
		DeltaUnavailable: "unavailable",
		DeltaState(99):   "unknown",
	}
	for state, want := range cases {
		if got := state.String(); got != want {
			t.Errorf("state %d: want %q, got %q", state, want, got)
		}
	}
}
