package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
)

func agentBootstrap(t *testing.T, p *Proxy) (*http.Request, func() bool) {
	t.Helper()
	p.config.Proxy.Auth = config.ProxyAuthConfig{Enabled: true, Keys: []config.ProxyAuthKey{{Name: "alice", Key: "alice-key"}}}
	p.config.AgentControls.Mode = "observe"
	runs, err := p.manager.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	g, err := runs.Start(session.AgentInitiator{Issuer: "issuer", Subject: "op", Runner: "local", Client: "alice", Profile: "supervisor"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	raw := g.JobID + ".worker"
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-ID", raw)
	req.Header.Set("X-Elida-API-Key", "alice-key")
	return req, func() bool { _, ok := runs.Register("local", g.JobID, g.Ticket, raw); return ok }
}

func TestAgentRunProbeIsolation(t *testing.T) {
	p, _, _ := stickyPair(t)
	req, register := agentBootstrap(t, p)
	w := serve(p, req)
	if w.Code != 200 || !register() {
		t.Fatal("bootstrap failed")
	}
	id := w.Header().Get("X-Session-ID")
	s, err := p.manager.Lookup(id)
	if err != nil || s == nil {
		t.Fatal("missing root session")
	}
	before := s.Snapshot()
	ws := &recordingWS{}
	p.SetWebSocketHandler(ws)
	for _, probe := range []*http.Request{httptest.NewRequest("GET", "/health", nil), upgradeRequest("")} {
		if probe.Header.Get("Upgrade") != "" {
			probe.URL.Path = "/ready"
		}
		probe.Header.Set("X-Session-ID", id)
		if got := serve(p, probe); got.Code != http.StatusForbidden {
			t.Errorf("reserved probe returned %d", got.Code)
		}
	}
	after := s.Snapshot()
	if ws.calls != 0 || before.RequestCount != after.RequestCount {
		t.Error("probe reached registered session")
	}
	if got := serve(p, httptest.NewRequest("GET", "/health", nil)); got.Code != 200 {
		t.Fatalf("ordinary probe: %d", got.Code)
	}
}

type failedAgentWriter struct{ *httptest.ResponseRecorder }

func (*failedAgentWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestAgentRunDelivery(t *testing.T) {
	for _, tc := range []struct{ mode, fault string }{
		{"standard", "write"}, {"buffered", "write"}, {"chunked", "block"}, {"direct", "read"}, {"chunked", "read"},
		{"direct", ""}, {"buffered", ""}, {"chunked", ""},
	} {
		t.Run(tc.mode+"/"+tc.fault, func(t *testing.T) {
			p, _, _ := stickyPair(t)
			req, register := agentBootstrap(t, p)
			contentType, body := "application/json", openAIReply
			if tc.mode != "standard" {
				req.Header.Set("Accept", "text/event-stream")
				contentType = "text/event-stream"
				body = "data: {}\n\ndata: [DONE]\n\n"
				if tc.mode != "direct" {
					p.policy = policy.NewEngine(continuityRule("blocked_marker"))
					p.config.Policy.Streaming.Mode = tc.mode
				}
			}
			if tc.fault == "block" {
				body = "data: blocked_marker\n\n"
			}
			p.router.GetDefaultBackend().Transport.RegisterProtocol("http", burstTransport(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				var resp io.Reader = strings.NewReader(body)
				if tc.fault == "read" {
					resp = io.MultiReader(resp, iotest.ErrReader(io.ErrUnexpectedEOF))
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Request: r, Body: io.NopCloser(resp)}, nil
			}))
			w := httptest.NewRecorder()
			if tc.fault == "write" {
				p.ServeHTTP(&failedAgentWriter{w}, req)
			} else {
				p.ServeHTTP(w, req)
			}
			if w.Code != 200 || tc.fault == "block" && !strings.Contains(w.Body.String(), "Stream blocked") {
				t.Fatalf("fixture did not exercise intended path: %d", w.Code)
			}
			if register() != (tc.fault == "") {
				t.Fatal("registration did not match delivery outcome")
			}
		})
	}
}

func TestAgentRunMissingOriginalTerms(t *testing.T) {
	p, _, _ := stickyPair(t)
	req, register := agentBootstrap(t, p)
	p.manager.EnableTermsObservation()
	p.config.Session.Agreement.Mode = "audit"
	first := req.Clone(t.Context())
	first.Body = io.NopCloser(strings.NewReader(`{"model":"gemma","functions":[],"messages":[{"role":"user","content":"hi"}]}`))
	first.ContentLength = -1
	w := serve(p, first)
	s, err := p.manager.Lookup(w.Header().Get("X-Session-ID"))
	if err != nil || w.Code != 200 || s == nil || s.AgreementHash() != "" {
		t.Fatal("expected an audited first turn without terms")
	}
	p.config.Session.Agreement.Mode = "enforce"
	if w := serve(p, req); w.Code != 200 || s.AgreementHash() == "" {
		t.Fatal("normal terms admission lost")
	}
	if s.AgentAgreementHash() != "" {
		t.Error("later turn supplied original agreement")
	}
	if register() {
		t.Error("registered on a subsequent turn")
	}
}

func TestAgentRunNamedClients(t *testing.T) {
	p, _, _ := stickyPair(t)
	req, register := agentBootstrap(t, p)
	p.config.Proxy.Auth.Keys = append(p.config.Proxy.Auth.Keys, config.ProxyAuthKey{Name: "bob", Key: "bob-key"})
	other := req.Clone(t.Context())
	other.Body = io.NopCloser(strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`))
	other.Header.Set("X-Elida-API-Key", "bob-key")
	raw := req.Header.Get("X-Session-ID")
	if w := serve(p, other); w.Code != 200 || w.Header().Get("X-Session-ID") != "bob:"+raw || register() {
		t.Fatal("wrong named owner")
	}
	if w := serve(p, req); w.Code != 200 || w.Header().Get("X-Session-ID") != "alice:"+raw || !register() {
		t.Fatal("assigned client lost its registration")
	}
}
