package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// StopStreams releases long-lived handlers before HTTP shutdown waits on them.
func (h *Handler) StopStreams() {
	h.stopStreams()
}

func (h *Handler) liveEvents(w http.ResponseWriter, r *http.Request) {
	if h.live == nil || principal(r).Subject == "" {
		http.Error(w, "authenticated control access required", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	epoch, head := h.live.Cursor()
	after := head
	gap := false
	if cursor := r.Header.Get("Last-Event-ID"); cursor != "" {
		owner, id, ok := strings.Cut(cursor, ":")
		n, err := strconv.ParseUint(id, 10, 64)
		if !ok || owner == "" || err != nil {
			http.Error(w, "invalid Last-Event-ID", http.StatusBadRequest)
			return
		}
		after = n
		gap = owner != epoch || n > head
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	send := func(name string, data []byte) bool {
		// Refresh the control server's write deadline for each frame, including
		// heartbeats. A client that stops reading cannot hold a writer forever.
		if err := rc.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return false
		}
		_, err := fmt.Fprintf(w, "id: %s:%d\nevent: %s\ndata: %s\n\n", epoch, after, name, data)
		return err == nil && rc.Flush() == nil
	}
	if r.Header.Get("Last-Event-ID") == "" && !send("ready", []byte("{}")) {
		return
	}
	heartbeat := time.NewTicker(5 * time.Second)
	defer heartbeat.Stop()
	for r.Context().Err() == nil && h.streamCtx.Err() == nil {
		ev, wake, expired := h.live.Next(after)
		if gap || expired {
			_, after = h.live.Cursor()
			if !send("gap", []byte(`{"resync":true}`)) {
				return
			}
			gap = false
			continue
		}
		if wake == nil {
			data, err := json.Marshal(ev)
			after = ev.Sequence
			if err != nil || !send(ev.Type, data) {
				return
			}
			continue
		}
		if err := rc.Flush(); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-h.streamCtx.Done():
			return
		case <-wake:
		case <-heartbeat.C:
			if !send("heartbeat", []byte("{}")) {
				return
			}
		}
	}
}
