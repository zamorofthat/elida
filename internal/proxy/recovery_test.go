package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"elida/internal/config"
	"elida/internal/websocket"
)

func TestStrictRecoveryAdmission(t *testing.T) {
	var hits int64
	backend := e2eBackend(&hits)
	defer backend.Close()
	p, m := newE2EProxy(t, backend.URL, nil)
	p.SetWebSocketHandler(websocket.NewHandler(&config.WebSocketConfig{}, "X-Session-ID", m, p.router))
	allowed := true
	m.SetSessionAdmission(func() bool { return allowed })
	request := func(id string, ws bool, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":"hello"}]}`))
		r.Header.Set("Content-Type", "application/json")
		if id != "" {
			r.Header.Set("X-Session-ID", id)
		}
		if ws {
			r.Method = "GET"
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != want || (want == 503 && w.Header().Get("Retry-After") == "") {
			t.Fatalf("session %q ws=%t got %d want %d", id, ws, w.Code, want)
		}
	}
	request("alive", false, 200)
	request("terminate", false, 200)
	allowed = false
	for _, ws := range []bool{false, true} {
		request("blocked", ws, http.StatusServiceUnavailable)
		request("", ws, http.StatusServiceUnavailable)
	}
	if atomic.LoadInt64(&hits) != 2 {
		t.Fatal("blocked requests reached upstream")
	}
	request("alive", false, 200)
	if !m.Kill("alive") || !m.Terminate("terminate") {
		t.Fatal("emergency controls unavailable")
	}
	request("alive", false, 403)
	request("terminate", false, 403)
	allowed = true
	request("blocked", false, 200)
}
