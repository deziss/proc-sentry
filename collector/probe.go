package collector

import (
	"encoding/json"
	"net/http"
)

// ProbeBody is the JSON returned by the probe endpoints. Exposing the fields makes a
// probe failure diagnosable from `kubectl describe pod` or a bare curl, instead of
// leaving an operator to guess whether readiness failed on staleness or on errors.
type ProbeBody struct {
	Status              string  `json:"status"`
	SnapshotAgeSeconds  float64 `json:"snapshot_age_seconds"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	Sequence            uint64  `json:"sequence"`

	// LoopStalled distinguishes "the loop is erroring" from "the loop is not running at
	// all". Without it a wedged exporter looks like a merely stale one in
	// `kubectl describe pod`, which sends an operator to look at /proc permissions
	// instead of at a hung mount.
	LoopStalled         bool    `json:"loop_stalled,omitempty"`
	LoopStallAgeSeconds float64 `json:"loop_stall_age_seconds,omitempty"`
}

// ProbeHandler serves a single health endpoint. ready selects /readyz semantics
// (freshness plus error budget) over /healthz semantics (error budget only).
//
// It lives in the collector package rather than in main so the exact status codes and
// bodies used by Kubernetes probes are covered by unit tests; an untested probe
// implementation is how a misconfigured readiness check silently takes a whole fleet
// out of the Service.
func (c *ProcCollector) ProbeHandler(ready bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := c.Health()
		ok := h.Live()
		if ready {
			ok = h.Ready()
		}

		body := ProbeBody{
			Status:              "ok",
			SnapshotAgeSeconds:  h.SnapshotAge.Seconds(),
			ConsecutiveFailures: h.ConsecutiveFailures,
			Sequence:            h.Sequence,
			LoopStalled:         h.LoopStalled,
			LoopStallAgeSeconds: h.LoopStallAge.Seconds(),
		}
		code := http.StatusOK
		if !ok {
			code = http.StatusServiceUnavailable
			if ready {
				body.Status = "not_ready"
			} else {
				body.Status = "not_live"
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	})
}

// MaxProbeBodyBytes bounds how much a probe response may occupy; the body is small by
// construction and a test asserts it stays that way.
const MaxProbeBodyBytes = 512
