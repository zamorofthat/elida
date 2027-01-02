package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"elida/internal/config"
	"elida/internal/proxy"
	"elida/internal/session"
	ws "elida/internal/websocket"
)

// A retained HTTP block on replica a must apply on upgrade. A socket on
// replica b in the same KV group must stay independent and block its own HTTP ID.
func TestRedisResponsesWebSocketKill(t *testing.T) {
	skipIfNoRedis(t)
	store := newTestRedisStore(t)
	before := session.NewManager(store, time.Minute)
	const oldID = "team:default-a"
	if before.GetOrCreate(oldID, "a", "") == nil || !before.KillWithBlock(oldID, &session.KillBlockConfig{Mode: session.KillBlockPermanent}) {
		t.Fatal("could not create pre-upgrade HTTP block")
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_ = conn.Write(r.Context(), websocket.MessageText, []byte("ready"))
		_, _, _ = conn.Read(r.Context())
	}))
	defer backend.Close()
	cfg := &config.Config{
		Session: config.SessionConfig{Header: "X-Session-ID", GenerateIfMissing: true},
		KV:      config.KVConfig{Enabled: true},
		Backends: map[string]config.BackendConfig{
			"a": {URL: backend.URL, Type: "openai", KVGroup: "replicas", Models: []string{"x"}, Default: true},
			"b": {URL: backend.URL, Type: "openai", KVGroup: "replicas", Models: []string{"x"}},
		},
	}
	cfg.Proxy.Auth.Enabled = true
	cfg.Proxy.Auth.Keys = []config.ProxyAuthKey{{Name: "team", Key: "key"}}
	cfg.Routing.Methods = []string{"header", "default"}
	m := session.NewManager(store, time.Minute)
	p, err := proxy.New(cfg, store, m)
	if err != nil {
		t.Fatal(err)
	}
	defer p.StopKV()
	p.SetWebSocketHandler(ws.NewHandler(&config.WebSocketConfig{}, cfg.Session.Header, m, p.GetRouter()))
	// A hijacked socket can outlive Server.Close. Wait for its final save
	// before verifying the block through the original manager.
	saved := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.ServeHTTP(w, r)
		if r.Header.Get("X-Backend") == "b" {
			close(saved)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
	h := http.Header{}
	h.Set("X-Elida-API-Key", "key")
	h.Set("X-Backend", "a")
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if conn != nil {
		_ = conn.CloseNow()
	}
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("upgrade ignored pre-upgrade block on %s: %v", oldID, err)
	}

	h.Set("X-Backend", "b")
	conn, resp, err = websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	if _, msg, err := conn.Read(ctx); err != nil || string(msg) != "ready" {
		t.Fatalf("independent socket: %q %v", msg, err)
	}
	if !m.Kill("team:default-b") {
		t.Fatal("socket did not use the existing HTTP identity for b")
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("socket still active after kill: %v", err)
	}

	select {
	case <-saved:
	case <-ctx.Done():
		t.Fatal("socket did not finish saving")
	}
	if sess, err := before.Acquire("team:default-b", "b", ""); err != nil || sess != nil {
		t.Fatalf("original HTTP identity no longer blocked after disconnect: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"x","input":"hi"}`))
	req.Header = h.Clone()
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("HTTP request ignored WebSocket block: %d", w.Code)
	}
}
