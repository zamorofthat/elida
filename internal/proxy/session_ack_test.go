package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/websocket"
)

type unavailableSessions struct{ *session.MemoryStore }

func (unavailableSessions) GetContext(context.Context, string) (*session.Session, error) {
	return nil, context.DeadlineExceeded
}

func TestSessionStoreFailureStopsAdmission(t *testing.T) {
	var hits int64
	backend := e2eBackend(&hits)
	defer backend.Close()
	cfg := config.DefaultConfig()
	cfg.Backend = backend.URL
	store := unavailableSessions{session.NewMemoryStore()}
	m := session.NewManager(store, cfg.Session.Timeout)
	p, err := New(cfg, store, m)
	if err != nil {
		t.Fatal(err)
	}
	p.SetWebSocketHandler(websocket.NewHandler(&config.WebSocketConfig{}, "X-Session-ID", m, p.router))
	for _, ws := range []bool{false, true} {
		for _, id := range []string{"s", ""} {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m1"}`))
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
			if w.Code != 503 || !strings.Contains(w.Body.String(), "session_store_unavailable") {
				t.Errorf("ws=%v id=%q returned %d %s", ws, id, w.Code, w.Body.String())
			}
		}
	}
	if atomic.LoadInt64(&hits) != 0 || store.Count(nil) != 0 {
		t.Error("lookup failure allowed an upstream request or created a session")
	}
}

type failedKillPublisher struct{ *session.CopyStore }

func (failedKillPublisher) PublishKill(*session.Session) error { return context.DeadlineExceeded }

func TestPolicyBlockDoesNotClaimUnconfirmedTermination(t *testing.T) {
	for _, target := range []string{"request", "response"} {
		t.Run(target, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"content":"private_marker"}`))
			}))
			defer backend.Close()
			cfg := config.DefaultConfig()
			cfg.Backend = backend.URL
			store := failedKillPublisher{session.NewCopyStore()}
			m := session.NewManager(store, cfg.Session.Timeout)
			p, err := New(cfg, store, m)
			if err != nil {
				t.Fatal(err)
			}
			p.policy = policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce", Rules: []policy.Rule{{
				Name: "marker", Type: "content_match", Target: policy.RuleTarget(target), Action: "terminate", Severity: "critical", Patterns: []string{"private_marker"},
			}}})
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":"private_marker"}]}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Session-ID", "s")
			w := httptest.NewRecorder()
			p.ServeHTTP(w, r)
			body := w.Body.String()
			if w.Code != 403 || strings.Contains(body, "private_marker") || strings.Contains(body, "session terminated") || strings.Contains(body, "session_terminated") {
				t.Errorf("unconfirmed policy termination: %d %s", w.Code, body)
			}
			if s, ok := m.Get("s"); !ok || !s.IsTerminated() {
				t.Error("expected a committed termination despite publisher failure")
			}
		})
	}
}
