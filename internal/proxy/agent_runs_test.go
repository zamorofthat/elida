package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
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
	return req, func() bool {
		_, registerErr := runs.RegisterNode(t.Context(), session.RunnerPrincipal{Runner: "local"}, session.RegisterRequest{
			JobID: g.JobID, Ticket: g.Ticket, SessionID: raw,
		})
		return registerErr == nil
	}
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
		{"standard", "write"}, {"standard", "unexpected-sse"}, {"buffered", "write"}, {"chunked", "block"}, {"direct", "read"}, {"chunked", "read"},
		{"direct", ""}, {"buffered", ""}, {"chunked", ""},
		{"direct", "missing"}, {"buffered", "missing"}, {"chunked", "missing"},
		{"direct", "untyped"}, {"direct", "json"}, {"direct", "wrong-protocol"}, {"direct", "incomplete"}, {"direct", "error"},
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
			switch tc.fault {
			case "block":
				body = "data: blocked_marker\n\n"
			case "missing":
				body = "data: {\"delta\":\"data: [DONE]\"}\n\n"
			case "wrong-protocol":
				body = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			case "unexpected-sse":
				contentType, body = "text/event-stream; charset=utf-8", "data: {}\n\n"
			case "untyped":
				contentType, body = "", "data: {}\n\n"
			case "json":
				contentType, body = "application/json", openAIReply
			case "incomplete":
				body = "data: [DONE]\n"
			case "error":
				body = "data: {\"error\":{\"message\":\"interrupted\"}}\n\ndata: [DONE]\n\n"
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
			if register() != (tc.fault == "" || tc.fault == "json") {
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

func TestAgentRunSessionHeader(t *testing.T) {
	const header = "X-Elida-Agent-Session"
	for _, mode := range []string{"off", "observe"} {
		t.Run(mode, func(t *testing.T) {
			primary, sent := replyingBackend(t, 500, "application/json", openAIReply)
			fallback, retried := replyingBackend(t, 200, "application/json", openAIReply)
			p := newFailoverProxy(t, []failoverBackend{
				{name: "primary", srv: primary, cfg: config.BackendConfig{URL: primary.URL, Type: "openai", Default: true, Models: []string{"gemma"}}},
				{name: "fallback", srv: fallback, cfg: config.BackendConfig{URL: fallback.URL, Type: "openai", Model: "fb-model", APIKey: "fallback-key"}},
			})
			p.config.Session.Header = header
			p.config.AgentControls.Mode = mode
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemma","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set(header, "legacy")
			req.Header.Set("X-Elida-Agent-Parent", "untrusted")
			w := serve(p, req)
			if len(sent()) == 0 || len(retried()) == 0 {
				t.Fatal("expected primary and fallback requests")
			}
			for _, upstream := range append(sent(), retried()...) {
				if upstream.header.Get(header) != "" || upstream.header.Get("X-Elida-Agent-Parent") != "" {
					t.Error("private header leaked to provider")
				}
			}
			if w.Code != 200 || w.Header().Get(header) != "legacy" {
				t.Fatalf("lost configured identity: HTTP %d, session %q", w.Code, w.Header().Get(header))
			}
		})
	}
}

func TestAgentRunAnthropicCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		ok         bool
	}{
		{"stop", "event: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n", true},
		{"partial", "event: message_delta\ndata: {\"type\":\"message_delta\"}\n\n", false},
		{"wrong-protocol", "data: [DONE]\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _ := enforcingPair(t)
			req, register := agentBootstrap(t, p)
			r := termsRequest(t, nil)
			r.Header.Set("X-Session-ID", req.Header.Get("X-Session-ID"))
			r.Header.Set("Accept", "text/event-stream")
			p.router.GetDefaultBackend().Transport.RegisterProtocol("http", burstTransport(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Request: r, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(tc.body)))}, nil
			}))
			if w := serve(p, r); w.Code != 200 || w.Body.String() != tc.body || register() != tc.ok {
				t.Fatalf("unexpected bootstrap result for HTTP %d, %q", w.Code, w.Body.String())
			}
		})
	}
}

func TestAgentRunRegisterAtFinalWrite(t *testing.T) {
	p, _, _ := stickyPair(t)
	synctest.Test(t, func(t *testing.T) {
		req, register := agentBootstrap(t, p)
		req.Header.Set("Accept", "text/event-stream")
		const body = "data: [DONE]\r\n\r\n"
		p.router.GetDefaultBackend().Transport.RegisterProtocol("http", burstTransport(func(r *http.Request) (*http.Response, error) {
			_ = r.Body.Close()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "Content-Length": {strconv.Itoa(len(body))}}, Request: r, Body: io.NopCloser(iotest.OneByteReader(strings.NewReader(body)))}, nil
		}))
		got := make(chan bool, 1)
		w := &kvClientWriter{httptest.NewRecorder(), func(sent string) {
			if sent == body {
				go func() { got <- register() }()
				synctest.Wait()
				if len(got) != 0 {
					t.Error("registration returned before final write completed")
				}
			}
		}}
		p.ServeHTTP(w, req)
		if w.Body.String() != body || !<-got {
			t.Fatal("registration raced successful delivery")
		}
	})
}

func TestAgentRunTranslatedCompletion(t *testing.T) {
	large := strings.Replace(openAIToolStreamReply, "Looking.", strings.Repeat("x", (1<<20)+1), 1)
	// The native stream can include data the translated stream omits.
	padded := strings.Replace(openAIToolStreamReply, `{"id":`, `{"metadata":"`+strings.Repeat("x", 2048)+`","id":`, 1)
	// The reverse also occurs when the converter expands a short event.
	short := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name, reply string
		limit       int
		register    bool
	}{
		{"complete", openAIToolStreamReply, 0, true},
		{"missing stop", strings.TrimSuffix(openAIToolStreamReply, "data: [DONE]\n\n"), 0, false},
		{"large default", large, 0, true},
		{"native over limit", padded, 1024, false},
		{"native allowed", padded, 4096, true},
		{"translated over limit", short, 64, false},
		{"translated allowed", short, 1024, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, primary, sent := crossPair(t, 200, "text/event-stream", tc.reply, allowCrossFormat("fallback"), approvedFallback)
			primary.down.Store(true)
			p.config.AgentControls.MaxEventBytes = tc.limit
			req, register := agentBootstrap(t, p)
			r := claudeRequest(true)
			r.Header.Set("X-Elida-API-Key", "alice-key")
			r.Header.Set("X-Session-ID", req.Header.Get("X-Session-ID"))
			w := serve(p, r)
			// The converter can synthesize message_stop from a finish_reason.
			if w.Code != 200 || len(sent()) != 1 || !strings.Contains(w.Body.String(), "event: message_stop\n") {
				t.Fatalf("expected a translated reply, HTTP %d", w.Code)
			}
			if got := register(); got != tc.register {
				t.Fatalf("registered=%v, want %v", got, tc.register)
			}
		})
	}
}
