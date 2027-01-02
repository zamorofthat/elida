package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"elida/internal/config"
	ws "elida/internal/websocket"
)

func testProxyCredentials() config.ProxyAuthConfig {
	return config.ProxyAuthConfig{
		Enabled: true, APIKey: "shared",
		Keys: []config.ProxyAuthKey{{Name: "dev", Key: "named"}},
	}
}

func TestProxyCredentialForwarding(t *testing.T) {
	for _, tc := range []struct {
		name, dedicated string
		auth, want      []string
		probe           bool
	}{
		{"named", "", []string{"Bearer named"}, nil, false},
		{"shared", "", []string{"Bearer shared"}, nil, false},
		{"probe", "", []string{"Bearer named"}, nil, true},
		{"provider", "named", []string{"Bearer provider"}, []string{"Bearer provider"}, false},
		{"basic", "shared", []string{"Basic abc"}, []string{"Basic abc"}, false},
		{"multiple", "named", []string{"Bearer provider", "Bearer shared", "Bearer named"}, []string{"Bearer provider"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, sent := replyingBackend(t, 200, "application/json", openAIReply)
			p, _ := newE2EProxy(t, srv.URL, func(c *config.Config) { c.Proxy.Auth = testProxyCredentials() })
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m1"}`))
			if tc.probe {
				req = httptest.NewRequest("GET", "/v1/models", nil)
			}
			if tc.dedicated != "" {
				req.Header.Set("X-Elida-API-Key", tc.dedicated)
			}
			for _, v := range tc.auth {
				req.Header.Add("Authorization", v)
			}
			req.Header.Set("X-Api-Key", "provider-api-key")
			w := serve(p, req)
			got := sent()
			if w.Code != http.StatusOK || len(got) != 1 {
				t.Fatalf("status=%d, requests=%d", w.Code, len(got))
			}
			h := got[0].header
			if h.Get("X-Elida-API-Key") != "" || !slices.Equal(h.Values("Authorization"), tc.want) || h.Get("X-Api-Key") != "provider-api-key" {
				t.Error("upstream must receive only provider credentials")
			}
		})
	}
}

func TestProxyCredentialsOnFailover(t *testing.T) {
	primary, first := replyingBackend(t, 500, "application/json", "{}")
	fallback, second := replyingBackend(t, 200, "application/json", anthropicReply)
	p := newFailoverProxy(t, []failoverBackend{
		{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "anthropic", Default: true, Models: []string{"claude-*"}, APIKey: "primary-api-key"}},
		{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "anthropic", Model: "claude-fb", APIKey: "fallback-api-key"}},
	})
	p.config.Proxy.Auth = testProxyCredentials()
	req := claudeRequest(false)
	req.Header.Set("Authorization", "Bearer named")
	w := serve(p, req)
	if w.Code != 200 || len(first()) != 1 || len(second()) != 1 {
		t.Fatalf("status=%d, requests=%d/%d", w.Code, len(first()), len(second()))
	}
	for name, h := range map[string]http.Header{"primary": first()[0].header, "fallback": second()[0].header} {
		if h.Get("Authorization") != "" || h.Get("X-Api-Key") != name+"-api-key" {
			t.Errorf("%s should receive only its own API key", name)
		}
	}
}

func TestProxyCredentialsOnWebSocket(t *testing.T) {
	for _, tc := range []struct{ dedicated, auth, want string }{
		{"", "Bearer named", ""},
		{"named", "Bearer provider", "Bearer provider"},
	} {
		headers := make(chan http.Header, 1)
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			headers <- r.Header.Clone()
			http.Error(w, "handshake recorded", http.StatusBadRequest)
		}))
		t.Cleanup(backend.Close)
		p, m := newE2EProxy(t, backend.URL, func(c *config.Config) { c.Proxy.Auth = testProxyCredentials() })
		p.SetWebSocketHandler(ws.NewHandler(&config.WebSocketConfig{}, "X-Session-ID", m, p.router))
		server := httptest.NewServer(p)
		t.Cleanup(server.Close)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		h := http.Header{}
		if tc.dedicated != "" {
			h.Set("X-Elida-API-Key", tc.dedicated)
		}
		h.Set("Authorization", tc.auth)
		conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: h})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.CloseNow() }()
		select {
		case got := <-headers:
			if got.Get("Authorization") != tc.want || got.Get("X-Elida-API-Key") != "" {
				t.Error("unexpected credential in upstream WebSocket handshake")
			}
		case <-ctx.Done():
			t.Fatal("missing upstream handshake")
		}
	}
}
