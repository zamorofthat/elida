//go:build kv_diagnostics

package proxy

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Only the diagnostic binary emits these records. The lab serializes turns
// within each synthetic session, so no trace header has to cross the proxy.
type kvLabTrace struct {
	decisionStart time.Time
	pacer         *labPacer
	// Snapshot and release share a monotonic origin per replica, so the
	// runner can validate recency across requests without wall-clock skew.
	PaceSnapshotNS int64  `json:"pace_snapshot_ns"`
	PaceReleaseNS  int64  `json:"pace_release_ns"`
	PacePrior      int    `json:"pace_prior"`
	PaceRecent     int    `json:"pace_recent"`
	PaceEligible   bool   `json:"pace_eligible"`
	PaceActive     int    `json:"pace_active"`
	PaceHead       int64  `json:"pace_head_us"`
	PaceArm        int64  `json:"pace_arm_us"`
	PaceWake       int64  `json:"pace_wake_us"`
	PaceEntry      int64  `json:"pace_entry_us"`
	PaceTarget     int64  `json:"pace_target_us"`
	PaceRelease    int64  `json:"pace_release_us"`
	PaceWaitNS     int64  `json:"pace_wait_ns"`
	PaceOrder      int    `json:"pace_order"`
	Start          int64  `json:"start_us"`
	Session        uint64 `json:"session"`
	Replica        string `json:"replica"`
	Reason         string `json:"reason"`
	Attempts       int    `json:"attempts"`
	Decision       int64  `json:"decision_us"`
	Dispatch       int64  `json:"dispatch_us"`
	First          int64  `json:"first_us"`
	End            int64  `json:"end_us"`
}

func (t *kvLabTrace) begin() { t.decisionStart = time.Now() }
func (t *kvLabTrace) decided(pacers *labPacers, route *kvRoute, sessionID string) {
	t.Decision = time.Since(t.decisionStart).Microseconds()
	if route != nil && route.backend != nil && strings.HasPrefix(sessionID, "alice:lab-") && os.Getenv("ELIDA_LAB_PACING") == "1" {
		t.pacer = pacers.forReplica(route.backend.Name)
	}
}
func kvLabDispatch(req *http.Request) error {
	if obs, _ := req.Context().Value(kvObservationKey{}).(*kvObservation); obs != nil {
		obs.lab.Attempts++
		if obs.lab.Attempts == 1 && obs.lab.pacer != nil {
			if err := obs.lab.pacer.wait(req.Context(), obs.start, &obs.lab); err != nil {
				return err
			}
		}
		obs.lab.Dispatch = time.Since(obs.start).Microseconds()
	}
	return nil
}
func (t *kvLabTrace) firstText(start time.Time) { t.First = time.Since(start).Microseconds() }

func (t *kvLabTrace) finish(start time.Time, id, replica, reason string) {
	if t.pacer != nil && t.PaceOrder > 0 {
		t.pacer.mu.Lock()
		t.pacer.active--
		t.pacer.mu.Unlock()
	}
	suffix, ok := strings.CutPrefix(id, "alice:lab-")
	if !ok {
		return
	}
	n, err := strconv.ParseUint(suffix, 10, 64)
	if err != nil {
		return
	}
	t.Session, t.Replica, t.Reason = n, replica, reason
	t.Start, t.End = start.UnixMicro(), time.Since(start).Microseconds()
	// One write per record. The runner checks for missing or malformed records.
	data, err := json.Marshal(t)
	if err == nil {
		_, _ = os.Stdout.Write(append(append([]byte("KV_TRACE "), data...), '\n'))
	}
}
