package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"elida/internal/config"
	"elida/internal/control"
	"elida/internal/session"
	ws "elida/internal/websocket"
)

func websocketIdentityEcho(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			kind, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if err := conn.Write(r.Context(), kind, data); err != nil {
				return
			}
		}
	}))
}

func TestWebSocketNamedClientIsolation(t *testing.T) {
	backend := websocketIdentityEcho(t)
	defer backend.Close()
	p, m := newE2EProxy(t, backend.URL, func(c *config.Config) {
		c.Proxy.Auth.Enabled = true
		c.Proxy.Auth.Keys = []config.ProxyAuthKey{{Name: "team-a", Key: "key-a"}, {Name: "team-b", Key: "key-b"}}
	})
	p.SetWebSocketHandler(ws.NewHandler(&config.WebSocketConfig{}, "X-Session-ID", m, p.router))
	server := httptest.NewServer(p)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dial := func(key string) *websocket.Conn {
		t.Helper()
		h := http.Header{}
		h.Set("X-Elida-API-Key", key)
		h.Set("X-Session-ID", "same")
		conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: h})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	echo := func(c *websocket.Conn) {
		t.Helper()
		if err := c.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
			t.Fatal(err)
		}
		if _, msg, err := c.Read(ctx); err != nil || string(msg) != "hello" {
			t.Fatalf("echo %q: %v", msg, err)
		}
	}
	a := dial("key-a")
	defer func() { _ = a.CloseNow() }()
	b := dial("key-b")
	defer func() { _ = b.CloseNow() }()
	echo(a)
	echo(b)
	if _, ok := m.Get("same"); ok {
		t.Fatal("named upgrades created a shared session")
	}
	for _, name := range []string{"team-a", "team-b"} {
		s, ok := m.Get(name + ":same")
		if !ok || s.Snapshot().Metadata["client"] != name {
			t.Fatalf("missing session or attribution for %s", name)
		}
	}
	if !m.Kill("team-a:same") {
		t.Fatal("kill failed")
	}
	if _, _, err := a.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("killed client did not close normally: %v", err)
	}
	echo(b)
}

func TestWebSocketUsesHTTPClientIdentity(t *testing.T) {
	for _, tc := range []struct{ name, id, claude, httpID string }{
		{"configured", "conversation", "ignored", "conversation"},
		{"claude", "", "conversation", "conversation"},
		{"default", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits int64
			p, m, closeBackend := keyedFixture(t, &hits, nil)
			defer closeBackend()
			p.SetWebSocketHandler(ws.NewHandler(&config.WebSocketConfig{}, "X-Session-ID", m, p.router))
			if code := send(p, "key-a", tc.httpID); code != 200 {
				t.Fatal(code)
			}
			sessions := m.ListAll()
			if len(sessions) != 1 || !m.Kill(sessions[0].ID) {
				t.Fatal("failed to kill HTTP session")
			}
			req := upgradeRequest("")
			req.Header.Set("Authorization", "Bearer key-a")
			if tc.id != "" {
				req.Header.Set("X-Session-ID", tc.id)
			}
			if tc.claude != "" {
				req.Header.Set("X-Claude-Code-Session-Id", tc.claude)
			}
			if got := serve(p, req).Code; got != http.StatusForbidden {
				t.Fatalf("killed HTTP identity upgraded with status %d", got)
			}
			if len(m.ListAll()) != 1 {
				t.Error("upgrade created an independent session")
			}
		})
	}
}

func TestWebSocketNamedClientRequiresIdentityWhenGenerationDisabled(t *testing.T) {
	var hits int64
	p, m, closeBackend := keyedFixture(t, &hits, func(cfg *config.Config) { cfg.Session.GenerateIfMissing = false })
	defer closeBackend()
	p.SetWebSocketHandler(ws.NewHandler(&config.WebSocketConfig{}, "X-Session-ID", m, p.router))
	r := upgradeRequest("key-a")
	if got := serve(p, r).Code; got != http.StatusForbidden || len(m.ListAll()) != 0 {
		t.Fatalf("status=%d, sessions=%d", got, len(m.ListAll()))
	}
}

func TestWebSocketNamedClientConcurrentVoiceControls(t *testing.T) {
	backend := websocketIdentityEcho(t)
	defer backend.Close()
	p, m := newE2EProxy(t, backend.URL, func(c *config.Config) {
		c.Proxy.Auth.Enabled = true
		c.Proxy.Auth.Keys = []config.ProxyAuthKey{{Name: "team", Key: "key"}}
	})
	cfg := &config.WebSocketConfig{}
	cfg.VoiceSessions.Enabled = true
	cfg.VoiceSessions.AutoStartSession = true
	handler := ws.NewHandler(cfg, "X-Session-ID", m, p.router)
	p.SetWebSocketHandler(handler)
	api := control.New(p.store, m)
	api.SetWebSocketHandler(handler)
	done := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.ServeHTTP(w, r)
		done <- struct{}{}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		t.Helper()
		h := http.Header{}
		h.Set("X-Elida-API-Key", "key")
		c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: h})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		if err := c.Write(ctx, websocket.MessageBinary, []byte{1}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.Read(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	request := func(method, path string) []byte {
		t.Helper()
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(method, "/control/voice"+path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	first := dial()
	sessions := m.ListAll()
	if len(sessions) != 1 || !strings.HasPrefix(sessions[0].ID, "team:default-") {
		t.Fatal("missing named default session")
	}
	id := sessions[0].ID
	initial := handler.ListVoiceSessions(id)
	if len(initial) != 1 {
		t.Fatal("first voice missing")
	}
	second := dial()
	var both struct {
		Voices []ws.VoiceSessionInfo `json:"voice_sessions"`
		Stats  ws.VoiceSessionStats  `json:"stats"`
	}
	if err := json.Unmarshal(request("GET", "/"+id), &both); err != nil || len(both.Voices) != 2 || both.Stats.ActiveSessions != 2 {
		t.Fatalf("expected two controllable voices, got %d, stats %+v, err %v", len(both.Voices), both.Stats, err)
	}
	var all struct {
		Total int            `json:"total"`
		Stats map[string]int `json:"stats"`
	}
	if err := json.Unmarshal(request("GET", ""), &all); err != nil || all.Total != 2 || all.Stats["active"] != 2 {
		t.Fatalf("global voice counts: %+v, err %v", all, err)
	}
	request("POST", "/"+id+"/"+initial[0].ID+"/hold")
	closeSocket := func(conn *websocket.Conn) {
		t.Helper()
		_ = conn.CloseNow()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("socket handler did not finish")
		}
	}
	closeSocket(first)
	remaining := handler.ListVoiceSessions(id)
	if len(remaining) != 1 || remaining[0].ID == initial[0].ID || remaining[0].State != "active" {
		t.Fatal("closing the first connection affected the second voice")
	}
	path := "/" + id + "/" + remaining[0].ID
	request("GET", path)
	request("POST", path+"/hold")
	request("POST", path+"/resume")
	request("POST", path+"/bye")
	request("GET", path)
	if err := json.Unmarshal(request("GET", "/"+id), &both); err != nil || both.Stats.CompletedSessions != 1 || both.Stats.ActiveSessions != 0 {
		t.Fatalf("completed call stats: %+v, err %v", both.Stats, err)
	}
	closeSocket(second)
	if handler.ListVoiceSessions(id) != nil || len(handler.VoiceParentIDs()) != 0 {
		t.Fatal("last disconnect left a voice manager registered")
	}
}

func TestWebSocketNamedClientKVGroupKill(t *testing.T) {
	p, _, _ := kvFixture(t, func(c *config.Config) {
		c.Proxy.Auth.Enabled = true
		c.Proxy.Auth.Keys = []config.ProxyAuthKey{{Name: "team", Key: "key"}}
	})
	p.SetWebSocketHandler(ws.NewHandler(&config.WebSocketConfig{}, "X-Session-ID", p.manager, p.router))
	chat := kvRequest("")
	chat.Header.Set("X-Elida-API-Key", "key")
	if w := serve(p, chat); w.Code != http.StatusOK || !p.manager.Kill("team:default-kv-group:replicas") {
		t.Fatalf("could not block implicit group session: %d", w.Code)
	}
	for _, backend := range []string{"a", "b"} {
		r := upgradeRequest("key")
		r.Header.Set("X-Backend", backend)
		if w := serve(p, r); w.Code != http.StatusForbidden {
			t.Errorf("upgrade on %s escaped the group block: %d", backend, w.Code)
		}
	}
	if n := len(p.manager.ListAll()); n != 1 {
		t.Fatalf("created %d sessions for the same named client and KV group", n)
	}

	// Only upgrades on these GET/alias paths share the chat POST block.
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil),
		httptest.NewRequest(http.MethodPost, "/ws", nil),
	} {
		req.Header.Set("X-Elida-API-Key", "key")
		req.Header.Set("X-Backend", "a")
		w := serve(p, req)
		if got := w.Header().Get("X-Session-ID"); w.Code != http.StatusOK || got != "team:default-a" {
			t.Errorf("%s %s: status %d, session %q", req.Method, req.URL.Path, w.Code, got)
		}
	}
}

func TestWebSocketNamedClientEarlyKillAttribution(t *testing.T) {
	backend := websocketIdentityEcho(t)
	defer backend.Close()
	p, m, store := newCopyStoreProxy(t, backend.URL)
	p.config.Proxy.Auth.Enabled = true
	p.config.Proxy.Auth.Keys = []config.ProxyAuthKey{{Name: "team", Key: "key"}}
	p.SetWebSocketHandler(ws.NewHandler(&config.WebSocketConfig{}, "X-Session-ID", m, p.router))
	server := httptest.NewServer(p)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := http.Header{}
	h.Set("X-Elida-API-Key", "key")
	h.Set("X-Session-ID", "job")
	conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: h})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	// A different controller reads the persisted copy before any socket save.
	peer := session.NewManager(store, time.Minute)
	var reported string
	peer.SetSessionEndCallback(func(s *session.Session) { reported = s.Snapshot().Metadata["client"] })
	if !peer.Kill("team:job") || reported != "team" {
		t.Fatalf("early kill attributed to %q", reported)
	}
}

func TestWebSocketNamedClientEndpointScope(t *testing.T) {
	for _, tc := range []struct {
		path, wantID string
		kv           bool
	}{
		{"/v1/responses", "team:default-a", true},
		{"/v1/realtime", "team:default-a", true},
		{"/v1/chat/completions", "team:default-kv-group:replicas", true},
		{"/v1/chat/completions", "team:default-a", false},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/")+"/"+tc.wantID, func(t *testing.T) {
			p, _, _ := kvFixture(t, func(c *config.Config) {
				c.KV.Enabled = tc.kv
				c.Proxy.Auth.Enabled = true
				c.Proxy.Auth.Keys = []config.ProxyAuthKey{{Name: "team", Key: "key"}}
			})
			defer p.StopKV()
			p.SetWebSocketHandler(ws.NewHandler(&config.WebSocketConfig{}, "X-Session-ID", p.manager, p.router))

			req := kvRequest("")
			req.URL.Path = tc.path
			req.Header.Set("X-Elida-API-Key", "key")
			req.Header.Set("X-Backend", "a")
			if w := serve(p, req); w.Code != http.StatusOK || !p.manager.Kill(tc.wantID) {
				t.Fatalf("HTTP status %d, expected session %q", w.Code, tc.wantID)
			}

			upgrade := upgradeRequest("key")
			upgrade.URL.Path = tc.path
			upgrade.Header.Set("X-Backend", "a")
			if w := serve(p, upgrade); w.Code != http.StatusForbidden || len(p.manager.ListAll()) != 1 {
				t.Fatalf("upgrade ignored HTTP block on %q: status %d, sessions %d", tc.wantID, w.Code, len(p.manager.ListAll()))
			}
		})
	}
}

func TestAgentRunCustomHeaderOnUpgrade(t *testing.T) {
	const header = "X-Elida-Agent-Session"
	p, _, _ := stickyPair(t)
	p.config.Session.Header = header
	p.SetWebSocketHandler(ws.NewHandler(&config.WebSocketConfig{}, header, p.manager, p.router))
	p.manager.GetOrCreate("legacy", "backend", "")
	if !p.manager.Kill("legacy") {
		t.Fatal("failed to kill existing session")
	}
	r := upgradeRequest("")
	r.Header.Set(header, "legacy")
	if w := serve(p, r); w.Code != http.StatusForbidden || len(p.manager.ListAll()) != 1 {
		t.Fatalf("upgrade bypassed killed session, HTTP %d", w.Code)
	}
}
