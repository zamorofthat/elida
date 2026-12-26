package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"elida/internal/config"
	ws "elida/internal/websocket"
)

func TestWebSocketNamedClientIsolation(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
