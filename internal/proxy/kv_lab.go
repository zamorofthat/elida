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
	Start         int64  `json:"start_us"`
	Session       uint64 `json:"session"`
	Replica       string `json:"replica"`
	Reason        string `json:"reason"`
	Attempts      int    `json:"attempts"`
	Decision      int64  `json:"decision_us"`
	Dispatch      int64  `json:"dispatch_us"`
	First         int64  `json:"first_us"`
	End           int64  `json:"end_us"`
}

func (t *kvLabTrace) begin()   { t.decisionStart = time.Now() }
func (t *kvLabTrace) decided() { t.Decision = time.Since(t.decisionStart).Microseconds() }
func kvLabDispatch(req *http.Request) {
	if obs, _ := req.Context().Value(kvObservationKey{}).(*kvObservation); obs != nil {
		obs.lab.Attempts++
		obs.lab.Dispatch = time.Since(obs.start).Microseconds()
	}
}
func (t *kvLabTrace) firstText(start time.Time) { t.First = time.Since(start).Microseconds() }

func (t *kvLabTrace) finish(start time.Time, id, replica, reason string) {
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
